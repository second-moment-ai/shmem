package staging

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/sharing"
	"github.com/second-moment-ai/shmem/internal/types"
)

// runReplay works every segment of root's replay to its end, one window
// at a time, and returns how many facts the windows evaluated.
func runReplay(t *testing.T, root, dbPath string, l scanLLM) int {
	t.Helper()
	pub := sharing.Publisher{Root: root, DBPath: dbPath, ActorUser: "dan", ActorAgent: "test"}
	evaluated := 0
	for guard := 0; Replay(root) != nil; guard++ {
		if guard > 100 {
			t.Fatal("the replay never finished")
		}
		for _, seg := range Replay(root).Pending() {
			res, err := ScanReplaySegment(pub, l, seg)
			if err != nil {
				t.Fatal(err)
			}
			evaluated += res.Evaluated
		}
	}
	return evaluated
}

// A replay evaluates the history from its start, by fact time, across
// its segments, and ends when every segment reaches its end. It never
// moves the arrival cursor or the last-scan time: those belong to the
// scans of new facts.
func TestReplayWalksHistoryAndLeavesTheArrivalCursor(t *testing.T) {
	root, dbPath := scanEnv(t)
	writeRules(t, root, "rules:\n  - title: gotchas\n    criteria: gotcha stuff\n")
	day := 24 * time.Hour
	insertAt(t, dbPath, "before the replay's start", time.Now().Add(-90*day))
	for i := 0; i < 6; i++ {
		insertAt(t, dbPath, "history", time.Now().Add(-time.Duration(60-5*i)*day))
	}
	skipArrived(root, dbPath) // the arrival cursor has already passed them
	before := loadScanState(root)

	r, err := StartReplay(root, dbPath, time.Now().Add(-75*day), 3, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Segments) != 3 {
		t.Fatalf("%d segments; want 3", len(r.Segments))
	}
	if _, total, _ := r.Progress(); total != 6 {
		t.Fatalf("replay totals %d facts; want the 6 after its start", total)
	}
	if n := runReplay(t, root, dbPath, scanLLM{nomination: `[]`}); n != 6 {
		t.Fatalf("the replay evaluated %d facts; want 6", n)
	}
	after := loadScanState(root)
	if after.Seq != before.Seq || !after.LastEval.Equal(before.LastEval) || after.Backlog != before.Backlog {
		t.Fatalf("scan state moved from %+v to %+v; a replay must leave it alone", before, after)
	}
}

// A replay window runs beside a scan of new facts: segments take their
// own locks, not the scan's.
func TestReplayRunsBesideTheScan(t *testing.T) {
	root, dbPath := scanEnv(t)
	writeRules(t, root, "rules:\n  - title: gotchas\n    criteria: gotcha stuff\n")
	insertAt(t, dbPath, "history", time.Now().Add(-10*24*time.Hour))
	if _, err := StartReplay(root, dbPath, time.Time{}, 1, false); err != nil {
		t.Fatal(err)
	}
	release := tryScanLock(root)
	defer release()
	res, err := ScanReplaySegment(sharing.Publisher{Root: root, DBPath: dbPath, ActorUser: "dan"}, scanLLM{nomination: `[]`}, 0)
	if err != nil || res.Evaluated != 1 {
		t.Fatalf("evaluated %d, %v; want the window while a scan holds its lock", res.Evaluated, err)
	}
}

// A fact stamped after the replay was asked for is the arrival cursor's,
// not the replay's.
func TestReplayStopsAtItsStart(t *testing.T) {
	root, dbPath := scanEnv(t)
	writeRules(t, root, "rules:\n  - title: gotchas\n    criteria: gotcha stuff\n")
	insertAt(t, dbPath, "history", time.Now().Add(-10*24*time.Hour))
	insertAt(t, dbPath, "stamped ahead", time.Now().Add(time.Hour))
	if _, err := StartReplay(root, dbPath, time.Time{}, 4, false); err != nil {
		t.Fatal(err)
	}
	if n := runReplay(t, root, dbPath, scanLLM{nomination: `[]`}); n != 1 {
		t.Fatalf("evaluated %d; want only the fact before the replay started", n)
	}
}

func TestStartReplayRefusesTheFuture(t *testing.T) {
	root, dbPath := scanEnv(t)
	if _, err := StartReplay(root, dbPath, time.Now().Add(time.Hour), 4, false); !errors.Is(err, ErrReplayFuture) {
		t.Fatalf("err %v; want ErrReplayFuture", err)
	}
	if Replay(root) != nil {
		t.Error("a refused replay should leave nothing behind")
	}
}

// Segments split the facts about evenly, run back to back over the whole
// range, and keep facts sharing an instant in one segment.
func TestSplitTimes(t *testing.T) {
	base := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	var stamps []time.Time
	for i := 0; i < 10; i++ {
		stamps = append(stamps, base.Add(time.Duration(i)*time.Hour))
	}
	tied := base.Add(20 * time.Hour)
	for i := 0; i < 4; i++ { // the even cut, at 7, falls inside these
		stamps = append(stamps, tied)
	}
	from, until := base.Add(-time.Hour), base.Add(30*time.Hour)
	segs := splitTimes(stamps, from, until, 2)
	if len(segs) != 2 || segs[0].Total+segs[1].Total != len(stamps) {
		t.Fatalf("segments %+v; want two covering all %d facts", segs, len(stamps))
	}
	if !segs[0].From.Equal(from) || !segs[0].Until.Equal(segs[1].From) || !segs[1].Until.Equal(until) {
		t.Fatalf("segments %+v; want them back to back over the range", segs)
	}
	if segs[0].Total != 7 {
		t.Fatalf("first segment holds %d facts; want 7", segs[0].Total)
	}

	stamps = stamps[:0]
	for i := 0; i < 6; i++ {
		stamps = append(stamps, tied)
	}
	segs = splitTimes(stamps, from, until, 2)
	if len(segs) != 1 || segs[0].Total != 6 {
		t.Fatalf("one instant: segments %+v; want a single segment", segs)
	}
	if one := splitTimes(nil, base, until, 8); len(one) != 1 {
		t.Fatalf("no facts: %d segments; want one", len(one))
	}
}

// A window cut to fit the prompt is cut between two instants, so facts
// sharing the last kept fact's instant are not stepped over.
func TestReplayCutKeepsTiedFactsTogether(t *testing.T) {
	_, dbPath := scanEnv(t)
	at := time.Now().Add(-48 * time.Hour)
	body := strings.Repeat("x", maxRawChars-100) // each fact near what the evaluator reads of one
	fit := evaluatorBudget / maxRawChars
	for i := 0; i < fit-2; i++ {
		insertAt(t, dbPath, body, at.Add(-time.Duration(fit-i)*time.Minute))
	}
	for i := 0; i < 6; i++ { // a batch written at one instant, straddling the budget
		insertAt(t, dbPath, body, at)
	}
	s := ReplaySegment{Until: time.Now(), Cursor: time.Unix(0, 0)}
	facts, through, read, done, err := segmentWindow(s, dbPath, scanWindow, "", "dan")
	if err != nil || done {
		t.Fatal(err, done)
	}
	if len(facts) != fit-2 || read != fit-2 || !through.Before(at) {
		t.Fatalf("window of %d facts (read %d) through %v; want it cut before the tied batch", len(facts), read, through)
	}
	s.Cursor = through
	if facts, _, _, _, _ = segmentWindow(s, dbPath, scanWindow, "", "dan"); len(facts) != 6 {
		t.Fatalf("next window %d facts; want the tied batch", len(facts))
	}
}

// A replay started while a window of an older one runs survives that
// window's save.
func TestNewReplaySurvivesAWindowOfTheOldOne(t *testing.T) {
	root, dbPath := scanEnv(t)
	insertAt(t, dbPath, "history", time.Now().Add(-30*24*time.Hour))
	old, err := StartReplay(root, dbPath, time.Now().Add(-90*24*time.Hour), 1, false)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Millisecond)
	fresh, err := StartReplay(root, dbPath, time.Time{}, 1, false)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := advanceSegment(root, old, 0, time.Now(), 1, true); got != nil {
		t.Fatalf("advancing the old replay returned %+v; want nothing", got)
	}
	if cur := Replay(root); cur == nil || !sameReplay(*cur, fresh) || cur.Segments[0].Done {
		t.Fatalf("replay %+v; want the new one, untouched", cur)
	}
}

// A replay window ends at the first session gap once it holds
// replaySessionMin facts, and at replaySessionCap, just before a request
// when one falls past the minimum; never between facts of one instant.
func TestSessionFit(t *testing.T) {
	base := time.Date(2026, 3, 1, 9, 0, 0, 0, time.UTC)
	work := func(n int, step time.Duration, prompts ...int) []types.Fact {
		out := make([]types.Fact, n)
		for i := range out {
			out[i] = types.Fact{Source: types.SourceTool, Metadata: map[string]string{"capture": "tool"}, Timestamp: base.Add(time.Duration(i) * step)}
		}
		for _, p := range prompts {
			out[p].Source, out[p].Metadata = types.SourceUser, nil
		}
		return out
	}
	shortThenLong := append(work(5, time.Minute), work(70, time.Second)...)
	for i := 5; i < len(shortThenLong); i++ {
		shortThenLong[i].Timestamp = shortThenLong[i].Timestamp.Add(2 * time.Hour)
	}
	straddle := work(75, time.Minute)
	for i := 55; i < len(straddle); i++ {
		straddle[i].Timestamp = straddle[54].Timestamp.Add(time.Minute)
	}
	for _, c := range []struct {
		name  string
		facts []types.Fact
		want  int
	}{
		{"few facts, however sparse", work(10, 2*time.Hour), 10},
		{"sparse notes fill the minimum", work(30, 2*time.Hour), replaySessionMin},
		{"one session under the cap", work(40, time.Minute), 40},
		{"a short session joins the next", shortThenLong, replaySessionCap},
		{"the cap falls before the latest request", work(80, time.Second, 10, 45), 45},
		{"a request before the minimum is not a cut", work(80, time.Second, 10), replaySessionCap},
		{"a cut backs off a tied run", straddle, 55},
		{"one instant is taken whole", work(70, 0), 70},
	} {
		if got := sessionFit(c.facts); got != c.want {
			t.Errorf("%s: sessionFit = %d; want %d", c.name, got, c.want)
		}
	}
	gapped := work(40, time.Minute)
	for i := 25; i < 40; i++ {
		gapped[i].Timestamp = gapped[i].Timestamp.Add(time.Hour)
	}
	if got := sessionFit(gapped); got != 25 {
		t.Errorf("gap at 25: sessionFit = %d; want 25", got)
	}
}

// More facts than the cap at one instant replay in one window, not
// cut with the rest stepped over.
func TestReplayWindowKeepsAnInstantWhole(t *testing.T) {
	_, dbPath := scanEnv(t)
	at := time.Now().Add(-72 * time.Hour)
	for i := 0; i < replaySessionCap+10; i++ {
		insertAt(t, dbPath, "batch", at)
	}
	s := ReplaySegment{Until: time.Now(), Cursor: time.Unix(0, 0)}
	facts, _, read, _, err := segmentWindow(s, dbPath, scanWindow, "", "dan")
	if err != nil || len(facts) != replaySessionCap+10 || read != replaySessionCap+10 {
		t.Fatalf("window of %d facts (read %d), %v; want all %d", len(facts), read, err, replaySessionCap+10)
	}
}

// A read of the replay beside a segment saving its progress sees the
// replay, never a file half written: a worker reading that would take
// the replay for gone and leave its segment unfinished.
func TestReplayReadBesideASave(t *testing.T) {
	root := t.TempDir()
	at := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	r := ReplayState{From: at, Until: at.Add(time.Hour), Segments: make([]ReplaySegment, 32)}
	if err := saveReplay(root, r); err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	saved := make(chan struct{})
	go func() {
		defer close(saved)
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
				advanceSegment(root, r, 0, at.Add(time.Duration(i)), 1, false)
			}
		}
	}()
	for i := 0; i < 2000; i++ {
		// readReplay takes no lock, so this is also what a reader in
		// another process sees.
		if readReplay(root) == nil {
			close(stop)
			<-saved
			t.Fatalf("read %d found no replay while one was being saved", i)
		}
	}
	close(stop)
	<-saved
}

// A window whose progress can't be saved is an error, not a window done:
// the replay on disk still has it to read, and so does the result.
func TestReplayWindowNotSavedIsAnError(t *testing.T) {
	root, dbPath := scanEnv(t)
	writeRules(t, root, "rules:\n  - title: gotchas\n    criteria: gotcha stuff\n")
	insertAt(t, dbPath, "history", time.Now().Add(-10*24*time.Hour))
	insertAt(t, dbPath, "more history", time.Now().Add(-5*24*time.Hour))
	if _, err := StartReplay(root, dbPath, time.Time{}, 2, false); err != nil {
		t.Fatal(err)
	}
	renameReplay = func(string, string) error { return errors.New("in use") }
	t.Cleanup(func() { renameReplay = os.Rename })

	pub := sharing.Publisher{Root: root, DBPath: dbPath, ActorUser: "dan"}
	res, err := ScanReplaySegment(pub, scanLLM{nomination: `[]`}, 0)
	if err == nil || !strings.Contains(err.Error(), "in use") {
		t.Fatalf("err = %v; want the failed save", err)
	}
	for name, r := range map[string]*ReplayState{"result": res.Replay, "disk": Replay(root)} {
		if r == nil || r.Segments[0].Windows != 0 || r.Segments[0].Facts != 0 {
			t.Errorf("%s replay = %+v; want the window still to read", name, r)
		}
	}
	if left, _ := filepath.Glob(filepath.Join(root, "staging-replay.json.*")); len(left) != 0 {
		t.Errorf("temporary files left behind: %v", left)
	}

	renameReplay = os.Rename
	if n := runReplay(t, root, dbPath, scanLLM{nomination: `[]`}); n != 2 {
		t.Fatalf("the replay evaluated %d facts once saves worked; want 2", n)
	}
}

// A replay only nominates: what a share-mode rule matches is staged for
// review, aimed at the rule's target, and nothing reaches the space.
// Asked to auto-share, it shares as a scan of new facts does.
func TestReplayNominatesUnlessAskedToShare(t *testing.T) {
	const rules = "rules:\n  - title: gotchas\n    criteria: gotcha stuff\n    mode: share\n    target: team-memories\n"
	l := scanLLM{nomination: `[{"title": "Old gotcha", "summary": "s", "rule": "gotchas", "fact_indices": [0, 1], "form": "raw"}]`}
	inSpace := func(dbPath string) int {
		memDB, _ := db.Open(dbPath, llm.NewMockLLM(), nil)
		defer memDB.Close()
		facts, _ := memDB.Store.AllByProject("team-memories")
		return len(facts)
	}
	seed := func(t *testing.T) (root, dbPath string) {
		root, dbPath = scanEnv(t)
		writeRules(t, root, rules)
		for i := 0; i < 2; i++ {
			insertAt(t, dbPath, "history", time.Now().Add(-time.Duration(30-i)*24*time.Hour))
		}
		skipArrived(root, dbPath)
		return root, dbPath
	}

	t.Run("nominates", func(t *testing.T) {
		root, dbPath := seed(t)
		r, err := StartReplay(root, dbPath, time.Time{}, 1, false)
		if err != nil || r.AutoShare {
			t.Fatalf("replay = %+v, %v", r, err)
		}
		runReplay(t, root, dbPath, l)
		staged := stagedItems(t, root)
		if len(staged) != 1 || staged[0].Target != "team-memories" || staged[0].Rule != "gotchas" {
			t.Fatalf("staged = %+v, want the match staged for review, aimed at the rule's target", staged)
		}
		if n := inSpace(dbPath); n != 0 {
			t.Errorf("the space holds %d facts; a replay must share nothing unasked", n)
		}
		// The same rule still shares what a scan of new facts finds.
		insertAt(t, dbPath, "new work", time.Now().Add(-2*time.Minute))
		insertAt(t, dbPath, "more new work", time.Now().Add(-time.Minute))
		res, err := Scan(root, dbPath, scanLLM{nomination: `[{"title": "New gotcha", "summary": "s", "rule": "gotchas", "fact_indices": [0, 1], "form": "raw"}]`}, time.Time{}, "", "dan", "test")
		if err != nil || len(res.AutoShared) != 1 {
			t.Fatalf("a scan of new facts should auto-share: %+v %v", res, err)
		}
	})

	t.Run("auto-share", func(t *testing.T) {
		root, dbPath := seed(t)
		r, err := StartReplay(root, dbPath, time.Time{}, 1, true)
		if err != nil || !r.AutoShare {
			t.Fatalf("replay = %+v, %v", r, err)
		}
		if saved := Replay(root); saved == nil || !saved.AutoShare {
			t.Fatalf("the saved replay lost its mode: %+v", saved)
		}
		runReplay(t, root, dbPath, l)
		if staged := stagedItems(t, root); len(staged) != 0 {
			t.Errorf("staged = %+v, want the match shared", staged)
		}
		if n := inSpace(dbPath); n < 2 {
			t.Errorf("the space holds %d facts, want the shared span", n)
		}
	})

	// A segment added to a sharing replay as nominate-only (the reads
	// pass's re-nominations) still stages its match for review.
	t.Run("nominate-only segment", func(t *testing.T) {
		root, dbPath := seed(t)
		r, err := StartReplay(root, dbPath, time.Time{}, 1, true)
		if err != nil || !r.AutoShare || len(r.Segments) != 1 {
			t.Fatalf("replay = %+v, %v", r, err)
		}
		r.Segments[0].NominateOnly = true
		if err := saveReplay(root, r); err != nil {
			t.Fatal(err)
		}
		runReplay(t, root, dbPath, l)
		staged := stagedItems(t, root)
		if len(staged) != 1 || staged[0].Target != "team-memories" {
			t.Fatalf("staged = %+v, want the match staged for review", staged)
		}
		if n := inSpace(dbPath); n != 0 {
			t.Errorf("the space holds %d facts; a nominate-only segment must share nothing", n)
		}
	})
}
