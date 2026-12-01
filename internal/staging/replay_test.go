package staging

import (
	"errors"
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
	if Replay(root) != nil || Backlog(root) {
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
	if !Backlog(root) {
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
