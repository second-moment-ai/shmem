package store

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/types"
)

func addFactAt(t *testing.T, s *FactStore, id, content string, ts time.Time) {
	t.Helper()
	if err := s.Add(types.Fact{ID: types.FactID(id), Content: content, Source: types.SourceLLM, Timestamp: ts}); err != nil {
		t.Fatalf("Add %s: %v", id, err)
	}
}

func factTimeMs(t *testing.T, s *FactStore, id string) (int64, bool) {
	t.Helper()
	var ms int64
	err := s.db.QueryRow(`SELECT t.ts_ms FROM fact_times t JOIN facts f ON f.rowid = t.rid WHERE f.id = ?`, id).Scan(&ms)
	if err != nil {
		return 0, false
	}
	return ms, true
}

// fact_times must agree with Go's UnixMilli to within the one millisecond
// SQLite's rounding allows (it rounds to the nearest millisecond, UnixMilli
// truncates), for every timestamp shape parseTimestamp accepts.
func TestFactTimes_MatchesGoMilliseconds(t *testing.T) {
	s, err := Open(tempDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	stamps := map[string]time.Time{
		"utc-nanos":   time.Date(2026, 3, 1, 12, 0, 5, 123456789, time.UTC),
		"utc-whole":   time.Date(2026, 3, 1, 12, 0, 5, 0, time.UTC),
		"east-offset": time.Date(2026, 3, 1, 21, 0, 5, 500000000, time.FixedZone("east", 9*3600)),
		"west-nines":  time.Date(2026, 3, 1, 7, 0, 5, 999999999, time.FixedZone("west", -5*3600)),
		"rounds-up":   time.Date(2026, 3, 1, 12, 0, 5, 500600000, time.UTC),
	}
	for id, ts := range stamps {
		addFactAt(t, s, id, "note", ts)
	}
	// Naive timestamps (no zone), as older Python writers stored them.
	for id, raw := range map[string]string{"naive-frac": "2026-03-01T12:00:05.25", "naive-whole": "2026-03-01T12:00:05"} {
		if _, err := s.db.Exec(`INSERT INTO facts (id, content, source, timestamp) VALUES (?, 'note', 'llm', ?)`, id, raw); err != nil {
			t.Fatal(err)
		}
		parsed, _ := parseTimestamp(raw)
		stamps[id] = parsed
	}

	for id, ts := range stamps {
		got, ok := factTimeMs(t, s, id)
		if !ok {
			t.Fatalf("%s: no fact_times row", id)
		}
		if d := got - ts.UnixMilli(); d < 0 || d > 1 {
			t.Errorf("%s: ts_ms = %d, want %d or one more", id, got, ts.UnixMilli())
		}
	}
}

func TestFactTimes_TracksDeleteAndSkipsUnparseable(t *testing.T) {
	s, err := Open(tempDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	addFactAt(t, s, "keep", "note", time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC))
	addFactAt(t, s, "gone", "note", time.Date(2026, 3, 2, 0, 0, 0, 0, time.UTC))
	if _, err := s.Delete("gone"); err != nil {
		t.Fatal(err)
	}
	if _, ok := factTimeMs(t, s, "gone"); ok {
		t.Error("deleted fact still has a fact_times row")
	}
	// A timestamp SQLite can't parse must not fail the insert.
	if _, err := s.db.Exec(`INSERT INTO facts (id, content, source, timestamp) VALUES ('bad', 'note', 'llm', 'not a time')`); err != nil {
		t.Fatalf("insert with unparseable timestamp: %v", err)
	}
	if _, ok := factTimeMs(t, s, "bad"); ok {
		t.Error("unparseable timestamp got a fact_times row")
	}
	if _, ok := factTimeMs(t, s, "keep"); !ok {
		t.Error("live fact lost its fact_times row")
	}
}

// A store written before fact_times existed is backfilled on open.
func TestFactTimes_BackfillExistingCorpus(t *testing.T) {
	dir := tempDir(t)
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	ts := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	addFactAt(t, s, "a", "note", ts)
	for _, stmt := range []string{
		`DROP TRIGGER fact_times_ai`, `DROP TRIGGER fact_times_ad`,
		`DROP TRIGGER fact_times_au`, `DROP TABLE fact_times`,
	} {
		if _, err := s.db.Exec(stmt); err != nil {
			t.Fatalf("teardown %q: %v", stmt, err)
		}
	}
	s.Close()

	s2, err := Open(dir)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer s2.Close()
	if got, ok := factTimeMs(t, s2, "a"); !ok || got != ts.UnixMilli() {
		t.Fatalf("backfill: ts_ms = %d (present %v), want %d", got, ok, ts.UnixMilli())
	}
}

// The window applies before LIMIT: the in-window match is returned even when
// better-scoring out-of-window matches would fill the limit.
func TestKeywordSearchIn_AppliesWindowBeforeLimit(t *testing.T) {
	s, err := Open(tempDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	old := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, id := range []string{"o1", "o2", "o3"} {
		addFactAt(t, s, id, "parquet parquet parquet", old)
	}
	recent := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	addFactAt(t, s, "r", "parquet and a lot of other words that dilute it", recent)

	if hits, _ := s.KeywordSearch(`"parquet"`, 2); len(hits) != 2 || hits[0].ID == "r" || hits[1].ID == "r" {
		t.Fatalf("unwindowed top 2 should be old facts, got %+v", hits)
	}
	w := TimeWindow{Since: recent.Add(-time.Hour)}
	hits, err := s.KeywordSearchIn(`"parquet"`, 2, w)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 || hits[0].ID != "r" {
		t.Fatalf("windowed search: got %+v, want [r]", hits)
	}

	ids, err := s.IDsInWindow(TimeWindow{Before: old.Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != 3 {
		t.Fatalf("IDsInWindow(before): got %v, want the three old facts", ids)
	}
}

// The window must reach FTS5 as a filter on its output, not as a rowid
// constraint: FTS5 would then run the MATCH once per in-window rowid, which
// takes minutes at scale. EXPLAIN QUERY PLAN shows a consumed rowid
// constraint as "=" in the virtual table's index string.
func TestKeywordSearchIn_WindowIsNotARowidConstraint(t *testing.T) {
	s, err := Open(tempDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	rows, err := s.db.Query(`EXPLAIN QUERY PLAN `+keywordSearchSQL(true), `"x"`, int64(0), int64(1), 10)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var id, parent, notused int
		var detail string
		if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(detail, "facts_fts") && strings.Contains(detail, ":=") {
			t.Fatalf("FTS5 scan takes a rowid constraint: %q", detail)
		}
	}
}

// A fact in the window's last millisecond is found even when SQLite rounds
// its timestamp up past the bound's truncated millisecond.
func TestKeywordSearchIn_WindowEdgeMillisecond(t *testing.T) {
	s, err := Open(tempDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	ts := time.Date(2026, 3, 1, 12, 0, 5, 500600000, time.UTC) // ts_ms rounds to ...501
	addFactAt(t, s, "edge", "parquet", ts)
	w := TimeWindow{Before: ts.Add(300 * time.Microsecond)} // UnixMilli ...500
	hits, err := s.KeywordSearchIn(`"parquet"`, 10, w)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 {
		t.Fatalf("windowed search missed the in-window fact at the edge: %+v", hits)
	}
}

// A store too old to have fact_times, opened read-only, never runs the
// migration. Windowed reads must still find its facts.
func TestFactTimes_ReadOnlyLegacyStore(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores file permissions")
	}
	ts := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	dir := makeReadOnlyStore(t, func(st *FactStore) {
		addFactAt(t, st, "a", "parquet rollout", ts)
		for _, stmt := range []string{
			`DROP TRIGGER fact_times_ai`, `DROP TRIGGER fact_times_ad`,
			`DROP TRIGGER fact_times_au`, `DROP TABLE fact_times`,
		} {
			if _, err := st.db.Exec(stmt); err != nil {
				t.Fatal(err)
			}
		}
	})
	st, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if !st.ReadOnly() {
		t.Fatal("store should be read-only")
	}

	w := TimeWindow{Since: ts.Add(-time.Hour)}
	hits, err := st.KeywordSearchIn(`"parquet"`, 10, w)
	if err != nil || len(hits) != 1 {
		t.Fatalf("windowed keyword search on a legacy read-only store = %+v, %v; want the fact", hits, err)
	}
	ids, err := st.IDsInWindow(w)
	if err != nil || len(ids) != 1 {
		t.Fatalf("IDsInWindow on a legacy read-only store = %v, %v; want [a]", ids, err)
	}
	rids, err := st.RowIDsInWindow(w)
	if err != nil || len(rids) != 1 {
		t.Fatalf("RowIDsInWindow on a legacy read-only store = %v, %v; want a's rowid", rids, err)
	}
	if n, err := st.CountTimes(); err != nil || n != 1 {
		t.Fatalf("CountTimes on a legacy read-only store = %d, %v; want 1", n, err)
	}
	if ids, err := st.RecentIDs(TimeWindow{}, 5); err != nil || len(ids) != 1 {
		t.Fatalf("RecentIDs on a legacy read-only store = %v, %v; want [a]", ids, err)
	}
	if ids, err := st.Neighbors("a", 5); err != nil || len(ids) != 1 {
		t.Fatalf("Neighbors on a legacy read-only store = %v, %v; want [a]", ids, err)
	}
	if in, err := st.InWindow([]types.FactID{"a"}, w); err != nil || !in["a"] {
		t.Fatalf("InWindow on a legacy read-only store = %v, %v; want a in", in, err)
	}
}
