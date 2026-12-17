package usage

import (
	"testing"
	"time"
)

// Uptake counts come from the same summary query: cited asks by verdict,
// and those with a session still waiting for one.
func TestSummaryUptake(t *testing.T) {
	setClock(t, time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC))
	d, _ := openTest(t)
	for _, r := range []Read{
		{Kind: KindAsk, SessionID: "s", NCited: 1, TotalMs: 1}, // taken
		{Kind: KindAsk, SessionID: "s", NCited: 1, TotalMs: 2}, // taken
		{Kind: KindAsk, SessionID: "s", NCited: 1, TotalMs: 3}, // not taken
		{Kind: KindAsk, SessionID: "s", NCited: 1, TotalMs: 4}, // undetermined
		{Kind: KindAsk, SessionID: "s", NCited: 1, TotalMs: 5}, // pending
		{Kind: KindAsk, NCited: 1, TotalMs: 6},                 // no session: never evaluated
		{Kind: KindAsk, SessionID: "s", TotalMs: 7},            // cited nothing
	} {
		r := r
		if err := insertRead(d, &r, "succeeded"); err != nil {
			t.Fatal(err)
		}
	}
	for ms, v := range map[int]string{1: "taken", 2: "taken", 3: "not_taken", 4: "undetermined"} {
		if _, err := d.db.Exec(`UPDATE activity_log SET uptake = ? WHERE total_ms = ?`, v, ms); err != nil {
			t.Fatal(err)
		}
	}
	s, err := d.Summary(Filter{})
	if err != nil {
		t.Fatal(err)
	}
	if s.Asks != 7 || s.AsksCited != 6 || s.AsksUsed != 2 || s.AsksNotUsed != 1 ||
		s.AsksUptakeUndetermined != 1 || s.AsksUptakePending != 1 || !s.UptakeKnown {
		t.Errorf("uptake counts: %+v", s)
	}
	if r, ok := s.UptakeRate(); !ok || r != 2.0/3 {
		t.Errorf("UptakeRate = %v %v", r, ok)
	}
	if _, ok := (Summary{}).UptakeRate(); ok {
		t.Error("UptakeRate with no verdicts")
	}
}

// A store whose usage log is at version 2, from before uptake, still
// reads (uptake counted as zero) rather than as no usage; a writer
// brings it to the current version.
func TestSummaryV2Store(t *testing.T) {
	setClock(t, time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC))
	d, dir := openTest(t)
	r := Read{Kind: KindAsk, SessionID: "s", NCited: 1}
	if err := insertRead(d, &r, "succeeded"); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`DROP INDEX idx_activity_uptake_pending`,
		`ALTER TABLE activity_log DROP COLUMN uptake_reason`,
		`ALTER TABLE activity_log DROP COLUMN uptake`,
		`UPDATE log_meta SET value = '2' WHERE key = 'usage_schema'`,
	} {
		if _, err := d.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	d.Close()

	s, err := LoadSummary(dir, Filter{})
	if err != nil {
		t.Fatal(err)
	}
	if s.Asks != 1 || s.AsksCited != 1 || s.AsksUsed != 0 || s.AsksUptakePending != 0 || s.UptakeKnown {
		t.Errorf("v2 summary: %+v", s)
	}

	w, err := OpenWriter(dir)
	if err != nil {
		t.Fatalf("OpenWriter on a v2 store: %v", err)
	}
	defer w.Close()
	if !SchemaReady(w.db) {
		t.Fatal("schema not upgraded")
	}
	s, err = w.Summary(Filter{})
	if err != nil || s.AsksUptakePending != 1 || !s.UptakeKnown {
		t.Errorf("after upgrade: pending %d, %v", s.AsksUptakePending, err)
	}
}
