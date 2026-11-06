package gateway

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	_ "github.com/second-moment-ai/shmem/internal/sqlitedrv"

	"github.com/second-moment-ai/shmem/internal/otlp"
)

// agwSchema mirrors agentgateway v1.5.0's request-log store, transcribed
// from a live gateway's `.schema` output.
const agwSchema = `
CREATE TABLE request_logs (
  id TEXT PRIMARY KEY, started_at TEXT NOT NULL, completed_at TEXT NOT NULL,
  duration_ms INTEGER NOT NULL, trace_id TEXT, span_id TEXT, http_status INTEGER,
  error TEXT, gen_ai_operation_name TEXT, gen_ai_provider_name TEXT,
  gen_ai_request_model TEXT, gen_ai_response_model TEXT, input_tokens INTEGER,
  output_tokens INTEGER, total_tokens INTEGER, cost REAL, agentgateway_user TEXT,
  agentgateway_group TEXT, user_agent_name TEXT, has_payload INTEGER NOT NULL,
  attributes_json TEXT NOT NULL);
CREATE TABLE request_log_payloads (
  log_id TEXT PRIMARY KEY REFERENCES request_logs(id) ON DELETE CASCADE,
  request_prompt_json TEXT, response_completion_json TEXT);`

func newLogStore(t *testing.T) (string, *sql.DB) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "agw-logs.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(agwSchema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return path, db
}

func insertRow(t *testing.T, db *sql.DB, id, at, user, group, prompt, completion string) {
	t.Helper()
	_, err := db.Exec(`INSERT INTO request_logs
		(id, started_at, completed_at, duration_ms, gen_ai_provider_name, gen_ai_response_model,
		 agentgateway_user, agentgateway_group, user_agent_name, has_payload, attributes_json)
		VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
		id, at, at, 10, "anthropic", "claude-opus-5", user, group, "claude-code", 1,
		`{"route":"llm:request","shmem_project":"acme-api"}`)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO request_log_payloads VALUES (?,?,?)`, id, prompt, completion); err != nil {
		t.Fatal(err)
	}
}

func genai(role, text string) string {
	return `{"role":"` + role + `","parts":[{"type":"text","text":"` + text + `"}]}`
}

func TestLogDBReadsRowsAndPayloads(t *testing.T) {
	path, db := newLogStore(t)
	insertRow(t, db, "r1", "2026-09-09T12:00:00Z", "alice@acme.test", "platform",
		"["+genai("user", "why cap retries at 3?")+"]",
		"["+genai("assistant", "to bound blast radius")+"]")

	log, err := OpenLogDB(path)
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()

	rows, payloads, err := log.Count(time.Time{})
	if err != nil || rows != 1 || payloads != 1 {
		t.Fatalf("Count = %d,%d,%v", rows, payloads, err)
	}

	var got []Record
	if err := log.Records(time.Time{}, 0, func(r Record) error { got = append(got, r); return nil }); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("want 1 record, got %d", len(got))
	}
	r := got[0]
	if r.User != "alice@acme.test" || r.Group != "platform" {
		t.Errorf("identity = %q/%q", r.User, r.Group)
	}
	if len(r.Prompt) != 1 || r.Prompt[0].Text != "why cap retries at 3?" {
		t.Errorf("prompt = %+v", r.Prompt)
	}
	if len(r.Completion) != 1 {
		t.Errorf("completion = %+v", r.Completion)
	}
	if r.Attrs["shmem_project"] != "acme-api" {
		t.Errorf("attributes_json not flattened: %+v", r.Attrs)
	}
	if r.Attrs["user_agent.name"] != "claude-code" {
		t.Errorf("user agent not carried: %+v", r.Attrs)
	}
}

// Rows must arrive oldest-first: the deduper keeps the first timestamp it
// sees, so replay order decides whether a turn is dated when it was said or
// when it was last re-sent.
func TestLogDBRecordsAreChronological(t *testing.T) {
	path, db := newLogStore(t)
	insertRow(t, db, "r3", "2026-09-09T12:02:00Z", "a", "g", "["+genai("user", "third")+"]", "[]")
	insertRow(t, db, "r1", "2026-09-09T12:00:00Z", "a", "g", "["+genai("user", "first")+"]", "[]")
	insertRow(t, db, "r2", "2026-09-09T12:01:00Z", "a", "g", "["+genai("user", "second")+"]", "[]")

	log, err := OpenLogDB(path)
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()

	var order []string
	_ = log.Records(time.Time{}, 0, func(r Record) error {
		order = append(order, r.Prompt[0].Text)
		return nil
	})
	want := []string{"first", "second", "third"}
	for i := range want {
		if i >= len(order) || order[i] != want[i] {
			t.Fatalf("order = %v, want %v", order, want)
		}
	}
}

func TestLogDBSinceFilter(t *testing.T) {
	path, db := newLogStore(t)
	insertRow(t, db, "old", "2026-09-01T12:00:00Z", "a", "g", "["+genai("user", "old")+"]", "[]")
	insertRow(t, db, "new", "2026-09-09T12:00:00Z", "a", "g", "["+genai("user", "new")+"]", "[]")

	log, _ := OpenLogDB(path)
	defer log.Close()
	since := time.Date(2026, 9, 5, 0, 0, 0, 0, time.UTC)
	rows, _, err := log.Count(since)
	if err != nil || rows != 1 {
		t.Fatalf("Count(since) = %d, %v; want 1", rows, err)
	}
}

func TestOpenLogDBRejectsNonGatewayFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "random.db")
	db, _ := sql.Open("sqlite", path)
	db.Exec(`CREATE TABLE unrelated (x INTEGER)`)
	db.Close()

	_, err := OpenLogDB(path)
	if err == nil {
		t.Fatal("opened a database with no request_logs table")
	}
	if !contains(err.Error(), "request_logs") {
		t.Errorf("error should name the missing table, got %v", err)
	}
}

func TestOpenLogDBPostgresIsAnExplicitGap(t *testing.T) {
	_, err := OpenLogDB("postgres://user@host/agentgateway")
	if err == nil {
		t.Fatal("postgres URL accepted; it is not supported")
	}
	if !contains(err.Error(), "not supported") {
		t.Errorf("error should say postgres is unsupported, got %v", err)
	}
}

func contains(s, sub string) bool {
	return len(s) >= len(sub) && (func() bool {
		for i := 0; i+len(sub) <= len(s); i++ {
			if s[i:i+len(sub)] == sub {
				return true
			}
		}
		return false
	})()
}

func TestFromOTLPMapsIdentityAndTool(t *testing.T) {
	rec := FromOTLP(otlp.Record{
		Time: time.Date(2026, 9, 9, 12, 0, 0, 0, time.UTC),
		Attrs: map[string]string{
			"shmem_identity":   "bob@acme.test",
			"shmem_team":       "payments",
			"gen_ai.tool.name": "jira_search",
			"shmem_tool_args":  `{"query":"retry budget"}`,
			"shmem_tool_res":   `{"content":"found 2"}`,
		},
	})
	if rec.User != "bob@acme.test" || rec.Group != "payments" {
		t.Errorf("identity = %q/%q", rec.User, rec.Group)
	}
	if rec.ToolName != "jira_search" {
		t.Errorf("tool = %q", rec.ToolName)
	}
	facts := rec.ToFacts(NewDeduper(), Options{})
	if len(facts) != 1 {
		t.Fatalf("want 1 fact, got %d", len(facts))
	}
}

// A record with no timestamp still needs one; otherwise facts sort to the
// epoch and the temporal index is useless.
func TestFromOTLPFillsMissingTimestamp(t *testing.T) {
	rec := FromOTLP(otlp.Record{Attrs: map[string]string{"shmem_identity": "x"}})
	if rec.Time.IsZero() {
		t.Error("missing timestamp was not backfilled")
	}
}
