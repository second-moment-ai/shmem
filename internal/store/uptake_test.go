package store

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/readfact"
	"github.com/second-moment-ai/shmem/internal/types"
	"github.com/second-moment-ai/shmem/internal/uptake"
)

var uptakeBase = time.Date(2026, 6, 1, 9, 0, 0, 0, time.UTC)

// setUptakeNow sets the evaluators' clock to uptakeBase plus d.
func setUptakeNow(t *testing.T, d time.Duration) {
	t.Helper()
	old := uptakeNow
	uptakeNow = func() time.Time { return uptakeBase.Add(d) }
	t.Cleanup(func() { uptakeNow = old })
}

// uptakeStore opens a store with usage on, holding enough unrelated facts
// that the words of the test's facts are rare (under 1% of facts), and
// the fact the asks cite.
func uptakeStore(t *testing.T) (*FactStore, string) {
	t.Helper()
	t.Setenv("SHMEM_USAGE", "on")
	setUptakeNow(t, time.Minute)
	dir := filepath.Join(t.TempDir(), "facts")
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	// A write indexes its facts for ranking only within
	// RankIndexWriteBudget of wall-clock time, and no backfill runs here
	// to index the rest. Lift the bound, so the word statistics count
	// every fact however slow the machine.
	budget := RankIndexWriteBudget
	t.Cleanup(func() { RankIndexWriteBudget = budget })
	RankIndexWriteBudget = 0
	var filler []types.Fact
	for i := 0; i < 1500; i++ {
		filler = append(filler, types.Fact{ID: types.FactID(fmt.Sprintf("filler-%d", i)),
			Content: fmt.Sprintf("gardening note %d about tomatoes", i), Source: types.SourceUser,
			Timestamp: uptakeBase.Add(-time.Hour)})
	}
	if err := s.AddBatch(filler); err != nil {
		t.Fatal(err)
	}
	addUptakeFact(t, s, "cited", types.SourceLLM, "", 0,
		"The flaky retries came from the watchdog throttle; we pinned grpcurl and bumped the backoff ceiling.", nil)
	if st, _ := s.TermStats(nil); st.Docs < 1000 {
		t.Fatalf("rank index holds %d facts", st.Docs)
	}
	return s, dir
}

func addUptakeFact(t *testing.T, s *FactStore, id string, src types.Source, session string, at time.Duration, content string, meta map[string]string) {
	t.Helper()
	m := map[string]string{}
	for k, v := range meta {
		m[k] = v
	}
	if session != "" {
		m["session_id"] = session
	}
	if err := s.Add(types.Fact{ID: types.FactID(id), Content: content, Source: src,
		Timestamp: uptakeBase.Add(at), Metadata: m}); err != nil {
		t.Fatal(err)
	}
}

const mcpAsk = "[mcp__shmem__ask_memory] {\"question\":\"why are the retries flaky?\"}\n" +
	"The watchdog throttle caused it [1]; grpcurl was pinned and the backoff ceiling raised.\n\nSources\n  [1] retries\n      cited\n" +
	"{\"answer\":\"The watchdog throttle caused it ⟦1⟧; grpcurl was pinned and the backoff ceiling raised.\",\"citations\":[]}"

// addAsk records an ask in session: its prompt, its activity_log row and
// cited retrievals row, and its captured fact (content) a second later.
func addAsk(t *testing.T, s *FactStore, session, content string) {
	t.Helper()
	addUptakeFact(t, s, session+"-prompt", types.SourceUser, session, 0, "why are the retries flaky?", nil)
	tool := "toolu_" + session
	readID := "r_" + session
	ts := uptakeBase.Add(500 * time.Millisecond).UnixMilli()
	if _, err := s.db.Exec(`INSERT INTO activity_log(event_type, status, ts_ms, read_id, session_id, tool_use_id, n_cited)
		VALUES ('ask', 'succeeded', ?, ?, ?, ?, 1)`, ts, readID, session, tool); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`INSERT INTO retrievals(fact_id, event_type, ts_ms, read_id, rank, cited) VALUES ('cited', 'ask', ?, ?, 1, 1)`,
		ts, readID); err != nil {
		t.Fatal(err)
	}
	addUptakeFact(t, s, session+"-ask", types.SourceTool, session, time.Second, content,
		readfact.Label(map[string]string{types.MetaToolUseID: tool}))
}

func addNext(t *testing.T, s *FactStore, session string, contents ...string) {
	t.Helper()
	for i, c := range contents {
		addUptakeFact(t, s, fmt.Sprintf("%s-next%d", session, i), types.SourceTool, session, time.Duration(2+i)*time.Second, c, nil)
	}
}

func uptakeOf(t *testing.T, s *FactStore, session string) (verdict, reason string) {
	t.Helper()
	var v, r *string
	if err := s.db.QueryRow(`SELECT uptake, uptake_reason FROM activity_log WHERE session_id = ?`, session).Scan(&v, &r); err != nil {
		t.Fatal(err)
	}
	if v != nil {
		verdict = *v
	}
	if r != nil {
		reason = *r
	}
	return verdict, reason
}

func evaluate(t *testing.T, s *FactStore, session string) int {
	t.Helper()
	n, err := s.EvaluateUptake(session, 4, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func TestUptake_Taken(t *testing.T) {
	s, _ := uptakeStore(t)
	addAsk(t, s, "S", mcpAsk)
	addNext(t, s, "S", "[Edit] internal/net/net.go\nraise the watchdog throttle", "[Bash] go test ./...\nok", "Raised the throttle on the watchdog.")
	if n := evaluate(t, s, "S"); n != 1 {
		t.Fatalf("decided %d", n)
	}
	if v, r := uptakeOf(t, s, "S"); v != string(uptake.Taken) || r != "" {
		t.Errorf("uptake %q %q", v, r)
	}
}

func TestUptake_NotTaken(t *testing.T) {
	s, _ := uptakeStore(t)
	addAsk(t, s, "S", mcpAsk)
	addNext(t, s, "S", "[Bash] ls\nREADME.md", "[Read] README.md\nhello", "Looked around the repository.")
	evaluate(t, s, "S")
	if v, _ := uptakeOf(t, s, "S"); v != string(uptake.NotTaken) {
		t.Errorf("uptake %q", v)
	}
}

// The window is open until NextActions facts or uptake.Window: the ask
// stays NULL, then is decided once time closes it.
func TestUptake_WindowNotClosed(t *testing.T) {
	s, _ := uptakeStore(t)
	addAsk(t, s, "S", mcpAsk)
	addNext(t, s, "S", "raise the watchdog throttle and pin grpcurl")
	if n := evaluate(t, s, "S"); n != 0 {
		t.Errorf("decided %d with the window open", n)
	}
	if v, _ := uptakeOf(t, s, "S"); v != "" {
		t.Errorf("uptake %q with the window open", v)
	}
	setUptakeNow(t, 16*time.Minute)
	evaluate(t, s, "S")
	if v, _ := uptakeOf(t, s, "S"); v != string(uptake.Taken) {
		t.Errorf("uptake %q once closed", v)
	}
}

func TestUptake_ClosedByTimeWithNoNext(t *testing.T) {
	s, _ := uptakeStore(t)
	addAsk(t, s, "S", mcpAsk)
	// A fact after the window does not count.
	addUptakeFact(t, s, "late", types.SourceLLM, "S", 20*time.Minute, "the watchdog throttle and grpcurl", nil)
	setUptakeNow(t, 30*time.Minute)
	evaluate(t, s, "S")
	if v, r := uptakeOf(t, s, "S"); v != string(uptake.Undetermined) || r != uptake.ReasonNoNext {
		t.Errorf("uptake %q %q", v, r)
	}
}

// Reads after the ask are not next actions, labelled or recognised by
// their content; nor is the user's prompt.
func TestUptake_ReadsExcluded(t *testing.T) {
	s, _ := uptakeStore(t)
	addAsk(t, s, "S", mcpAsk)
	addUptakeFact(t, s, "read1", types.SourceTool, "S", 2*time.Second,
		"[mcp__shmem__ask_memory] {\"question\":\"more\"}\nwatchdog throttle grpcurl backoff ceiling", readfact.Label(nil))
	addUptakeFact(t, s, "read2", types.SourceTool, "S", 3*time.Second,
		"[mcp__shmem__recall_memory] {\"query\":\"watchdog\"}\nwatchdog throttle grpcurl backoff ceiling", nil)
	// As captured before reads were labelled: the content alone says so.
	if _, err := s.db.Exec(`UPDATE facts SET metadata = json_remove(metadata, '$.` + readfact.Key + `') WHERE id = 'read2'`); err != nil {
		t.Fatal(err)
	}
	if ids, _ := s.ReadFactIDs([]types.FactID{"read2"}); ids["read2"] {
		t.Fatal("read2 still labelled")
	}
	addUptakeFact(t, s, "user", types.SourceUser, "S", 4*time.Second, "the watchdog throttle and grpcurl backoff ceiling", nil)
	addUptakeFact(t, s, "n1", types.SourceTool, "S", 5*time.Second, "[Bash] ls\nREADME.md", nil)
	addUptakeFact(t, s, "n2", types.SourceTool, "S", 6*time.Second, "[Read] README.md\nhello", nil)
	addUptakeFact(t, s, "n3", types.SourceLLM, "S", 7*time.Second, "Looked around the repository.", nil)
	if n := evaluate(t, s, "S"); n != 1 {
		t.Fatalf("decided %d", n)
	}
	if v, _ := uptakeOf(t, s, "S"); v != string(uptake.NotTaken) {
		t.Errorf("uptake %q: a read or prompt counted as a next action", v)
	}
}

// A distillation or a shared copy carries its sources' session, but is not
// something the agent did in it.
func TestUptake_SharingCopiesExcluded(t *testing.T) {
	s, _ := uptakeStore(t)
	addAsk(t, s, "S", mcpAsk)
	addUptakeFact(t, s, "gist", types.SourceLLM, "S", 2*time.Second, "watchdog throttle grpcurl backoff ceiling", map[string]string{"distilled_from": "x"})
	addUptakeFact(t, s, "copy", types.SourceLLM, "S", 3*time.Second, "watchdog throttle grpcurl backoff ceiling", map[string]string{"redacted_by": "x"})
	addUptakeFact(t, s, "n1", types.SourceTool, "S", 5*time.Second, "[Bash] ls\nREADME.md", nil)
	addUptakeFact(t, s, "n2", types.SourceTool, "S", 6*time.Second, "[Read] README.md\nhello", nil)
	addUptakeFact(t, s, "n3", types.SourceLLM, "S", 7*time.Second, "Looked around the repository.", nil)
	if n := evaluate(t, s, "S"); n != 1 {
		t.Fatalf("decided %d", n)
	}
	if v, _ := uptakeOf(t, s, "S"); v != string(uptake.NotTaken) {
		t.Errorf("uptake %q: what sharing wrote counted as a next action", v)
	}
}

// Captures of shmem's other memory tools and commands repeat stored
// facts verbatim, so they are not next actions either, and do not count
// toward the NextActions that close the window.
func TestUptake_ShmemToolsExcluded(t *testing.T) {
	s, _ := uptakeStore(t)
	addAsk(t, s, "S", mcpAsk)
	const facts = "\nThe flaky retries came from the watchdog throttle; we pinned grpcurl and bumped the backoff ceiling."
	for i, c := range []string{
		"[mcp__shmem__get_facts] {\"ids\":[\"cited\"]}" + facts,
		"[mcp__shmem__list_facts_since] {\"since\":\"2026-06-01\"}" + facts,
		"[Bash] shmem recall watchdog" + facts,
		"[Bash] SHMEM_ROOT=/tmp/x shmem stats --json" + facts,
		"[Bash] bash -lc 'shmem query grpcurl'" + facts,
	} {
		addUptakeFact(t, s, fmt.Sprintf("shmem%d", i), types.SourceTool, "S", time.Duration(2+i)*time.Second, c, nil)
	}
	addUptakeFact(t, s, "n1", types.SourceTool, "S", 10*time.Second, "[Bash] ls\nREADME.md", nil)
	addUptakeFact(t, s, "n2", types.SourceTool, "S", 11*time.Second, "[Read] README.md\nhello", nil)
	if n := evaluate(t, s, "S"); n != 0 {
		t.Fatalf("decided %d with two next actions and the window open", n)
	}
	addUptakeFact(t, s, "n3", types.SourceLLM, "S", 12*time.Second, "Looked around the repository.", nil)
	if n := evaluate(t, s, "S"); n != 1 {
		t.Fatalf("decided %d", n)
	}
	if v, _ := uptakeOf(t, s, "S"); v != string(uptake.NotTaken) {
		t.Errorf("uptake %q: a shmem tool capture counted as a next action", v)
	}
}

// The agent's own replies and tool calls just before the ask are its
// plan: carrying on with their words is not taking up the answer. Reads
// before the ask, and facts older than the window, are not the agent's.
func TestUptake_PriorActionsExcluded(t *testing.T) {
	s, _ := uptakeStore(t)
	addUptakeFact(t, s, "old", types.SourceLLM, "S", -20*time.Minute, "the grpcurl backoff ceiling", nil)
	addUptakeFact(t, s, "prior-read", types.SourceTool, "S", 100*time.Millisecond,
		"[mcp__shmem__get_facts] {}\ngrpcurl pinned backoff ceiling", nil)
	addUptakeFact(t, s, "prior", types.SourceLLM, "S", 300*time.Millisecond, "Plan: raise the watchdog throttle.", nil)
	addAsk(t, s, "S", mcpAsk)
	addNext(t, s, "S", "[Edit] internal/net/net.go\nraise the watchdog throttle", "[Bash] go test ./...\nok", "Raised the throttle on the watchdog.")
	if n := evaluate(t, s, "S"); n != 1 {
		t.Fatalf("decided %d", n)
	}
	if v, r := uptakeOf(t, s, "S"); v != string(uptake.NotTaken) {
		t.Errorf("uptake %q %q: the agent's own prior words counted", v, r)
	}
}

// setAskResponse gives session's ask fact its own transcript entry and
// the model response the entry belongs to.
func setAskResponse(t *testing.T, s *FactStore, session, msg, response string) {
	t.Helper()
	if _, err := s.db.Exec(`UPDATE facts SET metadata = json_set(metadata, '$.`+types.MetaMessageID+`', ?, '$.`+types.MetaResponseID+`', ?) WHERE id = ?`,
		msg, response, session+"-ask"); err != nil {
		t.Fatal(err)
	}
}

// A call in the ask's own model response was sent before the answer
// existed, even when it finished after it: its words are the agent's
// own, like any prior action. Claude Code writes each content block of a
// response as its own transcript entry, so the call's message_id differs
// from the ask's; the response id is what they share.
func TestUptake_SameMessagePriorExcluded(t *testing.T) {
	s, _ := uptakeStore(t)
	addAsk(t, s, "S", mcpAsk)
	setAskResponse(t, s, "S", "entry_ask", "resp_ask")
	addUptakeFact(t, s, "S-plan", types.SourceTool, "S", 1500*time.Millisecond,
		"[TodoWrite] raise the watchdog throttle; pin grpcurl",
		map[string]string{types.MetaMessageID: "entry_plan", types.MetaResponseID: "resp_ask"})
	addNext(t, s, "S", "[Edit] internal/net/net.go\nraise the watchdog throttle", "[Bash] go test ./...\nok", "Raised the throttle on the watchdog.")
	if n := evaluate(t, s, "S"); n != 1 {
		t.Fatalf("decided %d", n)
	}
	if v, r := uptakeOf(t, s, "S"); v != string(uptake.NotTaken) {
		t.Errorf("uptake %q %q: the agent's words in the ask's own message counted", v, r)
	}
}

func TestUptake_BashAsk(t *testing.T) {
	s, _ := uptakeStore(t)
	addAsk(t, s, "S", "[Bash] shmem ask \"why are the retries flaky?\"\n"+
		"The watchdog throttle caused it [1]; grpcurl was pinned and the backoff ceiling raised.\n\nSources\n  [1] retries\n")
	addNext(t, s, "S", "[Bash] grpcurl -plaintext localhost:9000 list", "raised the backoff ceiling", "done with that")
	evaluate(t, s, "S")
	if v, _ := uptakeOf(t, s, "S"); v != string(uptake.Taken) {
		t.Errorf("uptake %q", v)
	}
}

func TestUptake_NoAnswerFactOrCitedFacts(t *testing.T) {
	s, _ := uptakeStore(t)
	ts := uptakeBase.UnixMilli()
	// No captured fact for the tool call.
	if _, err := s.db.Exec(`INSERT INTO activity_log(event_type, status, ts_ms, read_id, session_id, tool_use_id, n_cited)
		VALUES ('ask', 'succeeded', ?, 'r_x', 'X', 'toolu_missing', 1)`, ts); err != nil {
		t.Fatal(err)
	}
	if n := evaluate(t, s, "X"); n != 0 {
		t.Errorf("gave up on the fact before the window closed")
	}
	// Cited facts not in the local store (a remote answer's).
	addAsk(t, s, "Y", mcpAsk)
	if _, err := s.db.Exec(`UPDATE retrievals SET fact_id = 'remote-only' WHERE read_id = 'r_Y'`); err != nil {
		t.Fatal(err)
	}
	setUptakeNow(t, 30*time.Minute)
	evaluate(t, s, "X")
	evaluate(t, s, "Y")
	if v, r := uptakeOf(t, s, "X"); v != string(uptake.Undetermined) || r != uptake.ReasonNoAnswerFact {
		t.Errorf("X: %q %q", v, r)
	}
	if v, r := uptakeOf(t, s, "Y"); v != string(uptake.Undetermined) || r != uptake.ReasonNoCitedFacts {
		t.Errorf("Y: %q %q", v, r)
	}
}

// Asks of any session whose window closed by time are settled when the
// store next opens; one whose window may still be open is left.
func TestUptake_CatchUpOnOpen(t *testing.T) {
	s, dir := uptakeStore(t)
	addAsk(t, s, "A", mcpAsk)
	addNext(t, s, "A", "raise the watchdog throttle")
	addAsk(t, s, "B", mcpAsk)
	// C's ask is recent: its window is still open.
	addUptakeFact(t, s, "C-prompt", types.SourceUser, "C", 25*time.Minute, "why are the retries flaky?", nil)
	if _, err := s.db.Exec(`INSERT INTO activity_log(event_type, status, ts_ms, read_id, session_id, tool_use_id, n_cited)
		VALUES ('ask', 'succeeded', ?, 'r_C', 'C', 'toolu_C', 1)`, uptakeBase.Add(25*time.Minute).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	s.Close()

	// One open settles both due asks only while its budget lasts: the
	// budget is wall-clock time from the open's first paced step, and the
	// yield before the second verdict has to fit in it. What the pass
	// leaves when the budget runs out is TestUptake_CatchUpSharesOpenPace's
	// subject, so this open gets a budget no stall spends, and its yield
	// does not sleep.
	budget := openBudget
	t.Cleanup(func() { openBudget = budget })
	openBudget = time.Hour
	countPaceSleeps(t)

	setUptakeNow(t, 30*time.Minute)
	s2, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	if v, _ := uptakeOf(t, s2, "A"); v != string(uptake.Taken) {
		t.Errorf("A: %q", v)
	}
	if v, r := uptakeOf(t, s2, "B"); v != string(uptake.Undetermined) || r != uptake.ReasonNoNext {
		t.Errorf("B: %q %q", v, r)
	}
	if v, _ := uptakeOf(t, s2, "C"); v != "" {
		t.Errorf("C decided with its window open: %q", v)
	}
}

// Usage off: nothing is evaluated.
func TestUptake_UsageOff(t *testing.T) {
	s, _ := uptakeStore(t)
	addAsk(t, s, "S", mcpAsk)
	setUptakeNow(t, 30*time.Minute)
	t.Setenv("SHMEM_USAGE", "off")
	if n := evaluate(t, s, "S"); n != 0 {
		t.Errorf("decided %d with usage off", n)
	}
}

// A Codex ask's fact carries no tool-use id; the hook run that saved it
// links the two.
func TestUptake_FactFoundThroughHookRun(t *testing.T) {
	s, _ := uptakeStore(t)
	addAsk(t, s, "S", mcpAsk)
	if _, err := s.db.Exec(`UPDATE facts SET metadata = json_remove(metadata, '$.` + types.MetaToolUseID + `') WHERE id = 'S-ask'`); err != nil {
		t.Fatal(err)
	}
	addNext(t, s, "S", "raise the watchdog throttle", "[Bash] ls\nx", "done")
	setUptakeNow(t, 30*time.Minute)
	evaluate(t, s, "S")
	if v, r := uptakeOf(t, s, "S"); v != string(uptake.Undetermined) || r != uptake.ReasonNoAnswerFact {
		t.Fatalf("without the hook run: %q %q", v, r)
	}
	if _, err := s.db.Exec(`UPDATE activity_log SET uptake = NULL, uptake_reason = NULL`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`INSERT INTO hook_runs(ts_ms, agent, event, session_id, tool_use_id, outcome, fact_id)
		VALUES (?, 'codex-cli', 'PostToolUse', 'S', 'toolu_S', 'saved', 'S-ask')`, uptakeBase.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	evaluate(t, s, "S")
	if v, _ := uptakeOf(t, s, "S"); v != string(uptake.Taken) {
		t.Errorf("through the hook run: %q", v)
	}
}

// Calls made in the same model response as the ask were sent before its
// answer existed: they are not next actions, however late they finished.
// Each is its own transcript entry (its own message_id); the response id
// is what they share with the ask.
func TestUptake_SameMessageNotNext(t *testing.T) {
	s, _ := uptakeStore(t)
	addAsk(t, s, "S", mcpAsk)
	setAskResponse(t, s, "S", "entry_ask", "resp_ask")
	for i, c := range []string{"[Bash] grep -rn watchdog\ninternal/net/watchdog.go: throttle", "[Bash] go test ./internal/net/\nwatchdog throttle ok"} {
		addUptakeFact(t, s, fmt.Sprintf("S-par%d", i), types.SourceTool, "S", time.Duration(2+i)*time.Second, c,
			map[string]string{types.MetaMessageID: fmt.Sprintf("entry_par%d", i), types.MetaResponseID: "resp_ask"})
	}
	for i, c := range []string{"[Bash] ls\nREADME.md", "[Bash] git status\nclean", "All done."} {
		addUptakeFact(t, s, fmt.Sprintf("S-next%d", i), types.SourceTool, "S", time.Duration(5+i)*time.Second, c,
			map[string]string{types.MetaMessageID: fmt.Sprintf("entry_next%d", i), types.MetaResponseID: "resp_next"})
	}
	if n := evaluate(t, s, "S"); n != 1 {
		t.Fatalf("decided %d", n)
	}
	if v, _ := uptakeOf(t, s, "S"); v != string(uptake.NotTaken) {
		t.Errorf("uptake %q: the ask's own message counted as next actions", v)
	}
}

// Another process holding the write lock leaves the ask pending at once,
// rather than waiting out busy_timeout.
func TestUptake_LockHeldLeavesPending(t *testing.T) {
	s, dir := uptakeStore(t)
	addAsk(t, s, "S", mcpAsk)
	addNext(t, s, "S", "raise the watchdog throttle", "[Bash] ls\nx", "done")

	blocker, err := sql.Open("sqlite", filepath.Join(dir, "shmem.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer blocker.Close()
	ctx := context.Background()
	conn, err := blocker.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	n, err := s.EvaluateUptake("S", 4, time.Second)
	if err != nil || n != 0 {
		t.Fatalf("with the lock held: decided %d, %v", n, err)
	}
	if d := time.Since(start); d > time.Second {
		t.Errorf("waited %v for the write lock", d)
	}
	if _, err := conn.ExecContext(ctx, "ROLLBACK"); err != nil {
		t.Fatal(err)
	}
	if v, _ := uptakeOf(t, s, "S"); v != "" {
		t.Errorf("decided %q with the lock held", v)
	}
	if n := evaluate(t, s, "S"); n != 1 {
		t.Errorf("after release: decided %d", n)
	}
}

// The open's pass shares the open's budget: once the backfills have
// spent it, it starts nothing, and between verdicts it yields.
func TestUptake_CatchUpSharesOpenPace(t *testing.T) {
	s, _ := uptakeStore(t)
	addAsk(t, s, "A", mcpAsk)
	addAsk(t, s, "B", mcpAsk)
	setUptakeNow(t, 30*time.Minute)

	s.openPace = &openPace{deadline: time.Now().Add(-time.Second), worked: 1}
	s.catchUpUptake()
	if v, _ := uptakeOf(t, s, "A"); v != "" {
		t.Errorf("A decided on a spent budget: %q", v)
	}
	if s.openPace != nil {
		t.Error("the pace outlived the open")
	}

	var sleeps int
	old := paceSleep
	paceSleep = func(time.Duration) { sleeps++ }
	t.Cleanup(func() { paceSleep = old })
	s.openPace = &openPace{deadline: time.Now().Add(time.Minute)}
	s.catchUpUptake()
	for _, sess := range []string{"A", "B"} {
		if v, _ := uptakeOf(t, s, sess); v == "" {
			t.Errorf("%s not decided", sess)
		}
	}
	if sleeps != 1 {
		t.Errorf("yielded %d times between two verdicts", sleeps)
	}
}

// Facts captured before response ids are matched to the ask's response
// by a shared message_id, as before.
func TestUptake_SameMessageIDFallback(t *testing.T) {
	s, _ := uptakeStore(t)
	addAsk(t, s, "S", mcpAsk)
	setAskResponse(t, s, "S", "msg_ask", "")
	for i, c := range []string{"[Bash] grep -rn watchdog\ninternal/net/watchdog.go: throttle", "[Bash] go test ./internal/net/\nwatchdog throttle ok"} {
		addUptakeFact(t, s, fmt.Sprintf("S-par%d", i), types.SourceTool, "S", time.Duration(2+i)*time.Second, c,
			map[string]string{types.MetaMessageID: "msg_ask"})
	}
	for i, c := range []string{"[Bash] ls\nREADME.md", "[Bash] git status\nclean", "All done."} {
		addUptakeFact(t, s, fmt.Sprintf("S-next%d", i), types.SourceTool, "S", time.Duration(5+i)*time.Second, c,
			map[string]string{types.MetaMessageID: "msg_next"})
	}
	if n := evaluate(t, s, "S"); n != 1 {
		t.Fatalf("decided %d", n)
	}
	if v, _ := uptakeOf(t, s, "S"); v != string(uptake.NotTaken) {
		t.Errorf("uptake %q: the ask's own message counted as next actions", v)
	}
}
