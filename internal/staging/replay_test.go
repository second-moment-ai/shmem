package staging

import (
	"errors"
	"strings"
	"testing"
	"time"
)

// A replay evaluates the history from its start, by fact time, and ends
// when it reaches the moment it was asked for.
func TestReplayWalksHistoryThenEnds(t *testing.T) {
	root, dbPath := scanEnv(t)
	writeRules(t, root, "rules:\n  - title: gotchas\n    criteria: gotcha stuff\n")
	l := scanLLM{nomination: `[]`}
	day := 24 * time.Hour
	insertAt(t, dbPath, "before the replay's start", time.Now().Add(-90*day))
	insertAt(t, dbPath, "early history", time.Now().Add(-60*day))
	insertAt(t, dbPath, "later history", time.Now().Add(-30*day))
	skipArrived(root, dbPath) // the arrival cursor has already passed them

	if _, err := StartReplay(root, time.Now().Add(-75*day)); err != nil {
		t.Fatal(err)
	}
	if !ScanDue(root, dbPath, "dan", false) {
		t.Error("a replay should make the next scan due at once")
	}
	res, err := Scan(root, dbPath, l, time.Time{}, "", "dan", "test")
	if err != nil || res.Evaluated != 2 {
		t.Fatalf("replay window: evaluated %d, %v; want the two facts after the start", res.Evaluated, err)
	}
	if res.Replay == nil || res.Replay.Windows != 1 || res.Replay.Facts != 2 || !res.More {
		t.Fatalf("replay progress %+v, more %v; want one window of two facts, more to come", res.Replay, res.More)
	}

	res, err = Scan(root, dbPath, l, time.Time{}, "", "dan", "test")
	if err != nil || res.Evaluated != 0 {
		t.Fatalf("after the history: evaluated %d, %v; want nothing", res.Evaluated, err)
	}
	if Replay(root) != nil || ScanDue(root, dbPath, "dan", false) {
		t.Error("the replay should end once it reaches the moment it was asked for")
	}
}

// New facts come first: a replay takes only scans with nothing newly
// arrived, and its cursor waits meanwhile.
func TestReplayYieldsToNewFacts(t *testing.T) {
	root, dbPath := scanEnv(t)
	writeRules(t, root, "rules:\n  - title: gotchas\n    criteria: gotcha stuff\n")
	l := scanLLM{nomination: `[]`}
	insertAt(t, dbPath, "history", time.Now().Add(-40*24*time.Hour))
	skipArrived(root, dbPath)
	if _, err := StartReplay(root, time.Time{}); err != nil {
		t.Fatal(err)
	}
	insertAt(t, dbPath, "just written", time.Now())

	res, err := Scan(root, dbPath, l, time.Time{}, "", "dan", "test")
	if err != nil || res.Evaluated != 1 || res.Replay != nil {
		t.Fatalf("evaluated %d (replay %+v), %v; want only the new fact", res.Evaluated, res.Replay, err)
	}
	if r := Replay(root); r == nil || r.Windows != 0 {
		t.Fatalf("replay %+v; want it waiting where it started", r)
	}
	if !ScanDue(root, dbPath, "dan", false) {
		t.Error("the replay should keep the next scan due")
	}
	res, err = Scan(root, dbPath, l, time.Time{}, "", "dan", "test")
	if err != nil || res.Evaluated != 1 || res.Replay == nil {
		t.Fatalf("evaluated %d (replay %+v), %v; want the history window", res.Evaluated, res.Replay, err)
	}
}

// A fact stamped after the replay was asked for is the arrival cursor's,
// not the replay's.
func TestReplayStopsAtItsStart(t *testing.T) {
	root, dbPath := scanEnv(t)
	writeRules(t, root, "rules:\n  - title: gotchas\n    criteria: gotcha stuff\n")
	insertAt(t, dbPath, "history", time.Now().Add(-10*24*time.Hour))
	insertAt(t, dbPath, "stamped ahead", time.Now().Add(time.Hour))
	skipArrived(root, dbPath)
	if _, err := StartReplay(root, time.Time{}); err != nil {
		t.Fatal(err)
	}
	res, err := Scan(root, dbPath, scanLLM{nomination: `[]`}, time.Time{}, "", "dan", "test")
	if err != nil || res.Evaluated != 1 {
		t.Fatalf("evaluated %d, %v; want only the fact before the replay started", res.Evaluated, err)
	}
}

func TestStartReplayRefusesTheFuture(t *testing.T) {
	root, _ := scanEnv(t)
	if _, err := StartReplay(root, time.Now().Add(time.Hour)); !errors.Is(err, ErrReplayFuture) {
		t.Fatalf("err %v; want ErrReplayFuture", err)
	}
	if Replay(root) != nil {
		t.Error("a refused replay should leave nothing behind")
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
	r := ReplayState{Until: time.Now(), Cursor: time.Unix(0, 0)}
	facts, through, done, err := replayWindow(r, dbPath, scanWindow, "", "dan")
	if err != nil || done {
		t.Fatal(err, done)
	}
	if len(facts) != fit-2 || !through.Before(at) {
		t.Fatalf("window of %d facts through %v; want it cut before the tied pair", len(facts), through)
	}
	r.Cursor = through
	if facts, _, _, _ = replayWindow(r, dbPath, scanWindow, "", "dan"); len(facts) == 0 {
		t.Fatal("the tied facts should lead the next window")
	}
}

// A replay started while a scan works on a window of an older one
// survives that scan's save.
func TestNewReplaySurvivesAScanOfTheOldOne(t *testing.T) {
	root, _ := scanEnv(t)
	old, err := StartReplay(root, time.Now().Add(-90*24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Millisecond)
	fresh, err := StartReplay(root, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	old.Windows, old.Cursor = 1, time.Now().Add(-80*24*time.Hour)
	advanceReplay(root, old)
	endReplay(root, old)
	if cur := Replay(root); cur == nil || !sameReplay(*cur, fresh) || cur.Windows != 0 {
		t.Fatalf("replay %+v; want the new one, untouched", cur)
	}
}
