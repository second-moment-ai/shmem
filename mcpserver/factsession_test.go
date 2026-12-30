package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/readfact"
	"github.com/second-moment-ai/shmem/internal/sharing"
	"github.com/second-moment-ai/shmem/internal/types"
)

// seedSession captures n facts of one session into alice's account, a
// minute apart, and returns their ids. Their content is "turn <i>".
func seedSession(t *testing.T, w factAPIWorld, session string, n int) []string {
	t.Helper()
	at := time.Date(2026, 5, 4, 9, 0, 0, 0, time.UTC)
	facts := make([]types.Fact, n)
	ids := make([]string, n)
	for i := range facts {
		facts[i] = types.Fact{ID: types.NewFactID(), Content: fmt.Sprintf("turn %d", i), Source: types.SourceUser,
			Timestamp: at.Add(time.Duration(i) * time.Minute), Metadata: map[string]string{"session_id": session}}
		if i%2 == 1 {
			facts[i].Source = types.SourceLLM
		}
		ids[i] = string(facts[i].ID)
	}
	if res, err := w.alice.BatchInsert(context.Background(), facts); err != nil || res.Stored != n {
		t.Fatalf("seed session: %+v %v", res, err)
	}
	return ids
}

func getSession(t *testing.T, w factAPIWorld, token, id, query string) (sharing.SessionView, string) {
	t.Helper()
	resp, body := get(t, w.srv+"/v1/facts/"+id+"/session"+query, map[string]string{"Authorization": "Bearer " + token})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("session of %s%s for %s: %d %s", id, query, token, resp.StatusCode, body)
	}
	var v sharing.SessionView
	if err := json.Unmarshal([]byte(body), &v); err != nil {
		t.Fatal(err)
	}
	return v, body
}

func contents(facts []sharing.SessionFact) []string {
	out := []string{}
	for _, f := range facts {
		out = append(out, f.Content)
	}
	return out
}

func wantTurns(t *testing.T, what string, got []sharing.SessionFact, want ...string) {
	t.Helper()
	if !slices.Equal(contents(got), append([]string{}, want...)) {
		t.Errorf("%s = %q, want %q", what, contents(got), want)
	}
}

// The owner reads their whole session around a fact, a page at a time.
func TestFactSessionOfOnesOwnFact(t *testing.T) {
	w := newFactAPIWorld(t)
	ids := seedSession(t, w, "sess-secret", 7)
	seedSession(t, w, "sess-other", 3) // captured at the same times

	v, _ := getSession(t, w, "alice-token", ids[3], "?limit=2")
	wantTurns(t, "before", v.Before, "turn 1", "turn 2")
	wantTurns(t, "after", v.After, "turn 4", "turn 5")
	if !v.MoreBefore || !v.MoreAfter || v.Scope != sharing.SessionOwn || v.Fact.ID != ids[3] || v.Fact.Speaker != "llm" {
		t.Errorf("view = %+v", v)
	}
	v, _ = getSession(t, w, "alice-token", ids[1], "?limit=2&side=before")
	wantTurns(t, "earlier", v.Before, "turn 0")
	if v.MoreBefore || len(v.After) != 0 {
		t.Errorf("the start of the session = %+v", v)
	}

	// A fact from no session has nothing around it.
	v, _ = getSession(t, w, "alice-token", w.kept, "")
	if len(v.Before)+len(v.After) != 0 || v.MoreBefore || v.MoreAfter {
		t.Errorf("a sessionless fact = %+v", v)
	}
	if resp, body := get(t, w.srv+"/v1/facts/"+ids[1]+"/session?side=up", map[string]string{"Authorization": "Bearer alice-token"}); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("a bad side: %d %s", resp.StatusCode, body)
	}
}

// A teammate reads only what the project they were given holds of the
// session. What was kept back is neither shown, counted, nor hinted at.
func TestFactSessionOfASharedFact(t *testing.T) {
	w := newFactAPIWorld(t)
	ids := seedSession(t, w, "sess-secret", 7)
	call(t, w.alice, "create_project", map[string]any{"name": "private-plans"})
	call(t, w.alice, "share_facts", map[string]any{"fact_ids": []string{ids[1], ids[3]}, "to": "team"})
	call(t, w.alice, "share_facts", map[string]any{"fact_ids": []string{ids[5]}, "to": "private-plans"})

	v, body := getSession(t, w, "bob-token", ids[3], "?limit=1")
	wantTurns(t, "before", v.Before, "turn 1")
	wantTurns(t, "after", v.After)
	if v.MoreBefore || v.MoreAfter || v.Scope != sharing.SessionShared || v.Project == "" {
		t.Errorf("bob's view = %+v", v)
	}
	for _, secret := range []string{"sess-secret", "private-plans", ids[2], ids[5], "turn 2"} {
		if strings.Contains(body, secret) {
			t.Errorf("bob's view reveals %q: %s", secret, body)
		}
	}
	// The project it names pages on; one bob can't read finds nothing.
	v, _ = getSession(t, w, "bob-token", ids[1], "?side=after&project="+v.Project)
	wantTurns(t, "later", v.After, "turn 3")

	for name, c := range map[string][2]string{
		"bob, an unshared fact of the session": {"bob-token", ids[2]},
		"bob, through another project":         {"bob-token", ids[3] + "?project=alice/private-plans"},
		"carol":                                {"carol-token", ids[3]},
	} {
		id, query, _ := strings.Cut(c[1], "?")
		resp, body := get(t, w.srv+"/v1/facts/"+id+"/session?"+query, map[string]string{"Authorization": "Bearer " + c[0]})
		if resp.StatusCode != http.StatusNotFound || !strings.Contains(body, errFactNotVisible.Error()) {
			t.Errorf("%s: %d %s, want 404", name, resp.StatusCode, body)
		}
	}

	// Unsharing a neighbour takes it out of the view.
	call(t, w.alice, "unshare_facts", map[string]any{"fact_id": ids[1], "from": "team", "only_this": true})
	v, _ = getSession(t, w, "bob-token", ids[3], "")
	wantTurns(t, "before, once unshared", v.Before)

	// The owner still sees all of it.
	v, _ = getSession(t, w, "alice-token", ids[3], "")
	wantTurns(t, "alice's before", v.Before, "turn 0", "turn 1", "turn 2")
}

// A read of memory captured into a shared project never reaches a
// teammate, and leaves no trace in the session they see.
func TestFactSessionLeavesOutReads(t *testing.T) {
	w := newFactAPIWorld(t)
	ids := seedSession(t, w, "s", 2)
	call(t, w.alice, "share_facts", map[string]any{"fact_ids": ids, "to": "team"})
	read := types.Fact{ID: types.NewFactID(), Content: "a read", Source: types.SourceTool, Project: "team",
		Timestamp: time.Date(2026, 5, 4, 9, 30, 0, 0, time.UTC),
		Metadata:  readfact.Label(map[string]string{"session_id": "s", readfact.KeyTool: "ask_memory"})}
	if res, err := w.alice.BatchInsert(context.Background(), []types.Fact{read}); err != nil || res.Stored != 1 {
		t.Fatalf("seed read: %+v %v", res, err)
	}
	v, _ := getSession(t, w, "bob-token", ids[1], "?limit=1")
	wantTurns(t, "after", v.After)
	if v.MoreAfter {
		t.Error("more_after counts a read")
	}
	v, _ = getSession(t, w, "alice-token", ids[1], "?limit=1")
	wantTurns(t, "alice's after", v.After, "a read")
}

// A copy a share made is read in its original's place: by its owner with
// the original left out, and by a teammate with no sign of an original.
func TestFactSessionOfAnEditedCopy(t *testing.T) {
	w := newFactAPIWorld(t)
	ids := seedSession(t, w, "s", 5)
	call(t, w.alice, "share_facts", map[string]any{"fact_ids": []string{ids[1], ids[3]}, "to": "team"})
	var res ShareResult
	if _, err := w.alice.CallToolStructured(context.Background(), "share_facts", map[string]any{
		"fact_ids": []string{ids[2]}, "to": "team", "edited_content": "turn two, tidied"}, &res); err != nil || len(res.FactIDs) != 1 {
		t.Fatalf("share edited: %+v %v", res, err)
	}
	copyID := res.FactIDs[0]

	v, _ := getSession(t, w, "alice-token", copyID, "")
	wantTurns(t, "alice's before", v.Before, "turn 0", "turn 1")
	wantTurns(t, "alice's after", v.After, "turn 3", "turn 4")

	v, body := getSession(t, w, "bob-token", copyID, "")
	wantTurns(t, "bob's before", v.Before, "turn 1")
	wantTurns(t, "bob's after", v.After, "turn 3")
	if v.Fact.Content != "turn two, tidied" || strings.Contains(body, ids[2]) {
		t.Errorf("bob's view of the copy = %s", body)
	}

	// Around another fact, bob finds the copy where the original was, and
	// alice finds the original alone.
	v, _ = getSession(t, w, "bob-token", ids[1], "")
	wantTurns(t, "bob's after turn 1", v.After, "turn two, tidied", "turn 3")
	v, _ = getSession(t, w, "alice-token", ids[1], "")
	wantTurns(t, "alice's after turn 1", v.After, "turn 2", "turn 3", "turn 4")

	// An edit of the copy keeps the place too.
	if _, err := w.alice.CallToolStructured(context.Background(), "share_facts", map[string]any{
		"fact_ids": []string{copyID}, "to": "team", "edited_content": "turn two, tidier"}, &res); err != nil || len(res.FactIDs) != 1 {
		t.Fatalf("share the revision: %+v %v", res, err)
	}
	v, _ = getSession(t, w, "bob-token", res.FactIDs[0], "")
	wantTurns(t, "bob's after the revision", v.After, "turn 3")
}

// A fact written from others belongs to the session they share, whether or
// not it was stamped with it (those from before are not), and to none when
// they span several.
func TestFactSessionOfADistilledFact(t *testing.T) {
	w := newFactAPIWorld(t)
	ids, other := seedSession(t, w, "s", 4), seedSession(t, w, "other", 2)
	distilled := func(content, session string, from ...string) string {
		t.Helper()
		meta := map[string]string{"distilled_from": strings.Join(from, ",")}
		if session != "" {
			meta["session_id"] = session
		}
		f := types.Fact{ID: types.NewFactID(), Content: content, Source: types.SourceLLM,
			Timestamp: time.Date(2026, 5, 4, 12, 0, 0, 0, time.UTC), Metadata: meta}
		if res, err := w.alice.BatchInsert(context.Background(), []types.Fact{f}); err != nil || res.Stored != 1 {
			t.Fatalf("seed distilled: %+v %v", res, err)
		}
		return string(f.ID)
	}
	stamped := distilled("the gist", "s", ids[0], ids[1])
	v, _ := getSession(t, w, "alice-token", stamped, "")
	wantTurns(t, "before the gist", v.Before, "turn 0", "turn 1", "turn 2", "turn 3")
	v, _ = getSession(t, w, "alice-token", ids[3], "")
	wantTurns(t, "after turn 3", v.After, "the gist")
	if len(v.After) == 1 && !v.After[0].Distilled {
		t.Error("the owner isn't told the gist is distilled")
	}

	unstamped := distilled("an older gist", "", ids[1], ids[0])
	call(t, w.alice, "share_facts", map[string]any{"fact_ids": []string{ids[0], ids[2], unstamped, stamped}, "to": "team"})
	v, _ = getSession(t, w, "alice-token", unstamped, "")
	wantTurns(t, "before the older gist", v.Before, "turn 0", "turn 1")
	wantTurns(t, "after the older gist", v.After, "turn 2", "turn 3", "the gist")
	v, body := getSession(t, w, "bob-token", unstamped, "")
	wantTurns(t, "bob's before the older gist", v.Before, "turn 0")
	wantTurns(t, "bob's after the older gist", v.After, "turn 2", "the gist")
	if strings.Contains(body, "distilled") || strings.Contains(body, ids[1]) {
		t.Errorf("bob learns how the fact was made: %s", body)
	}

	// distill_facts stamps it: here on a window holding one session, then
	// on one holding two.
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"TITLE: The turns\n\n[0] User took turns."},"finish_reason":"stop"}]}`))
	}))
	t.Cleanup(model.Close)
	t.Setenv("SHMEM_SCAN_PROVIDER", "openai")
	t.Setenv("SHMEM_SCAN_MODEL", "stub")
	t.Setenv("SHMEM_OPENAI_BASE_URL", model.URL)
	t.Setenv("SHMEM_OPENAI_API_KEY", "stub")
	distill := func(project string) string {
		t.Helper()
		var res DistillResult
		if _, err := w.alice.CallToolStructured(context.Background(), "distill_facts", map[string]any{"since": "2026-01-01", "project": project}, &res); err != nil || res.FactID == "" {
			t.Fatalf("distill_facts: %+v %v", res, err)
		}
		return res.FactID
	}
	call(t, w.alice, "create_project", map[string]any{"name": "one"})
	call(t, w.alice, "share_facts", map[string]any{"fact_ids": []string{ids[0], ids[1]}, "to": "one"})
	v, _ = getSession(t, w, "alice-token", distill("one"), "?limit=50")
	wantTurns(t, "before a distillation of one session", v.Before, "turn 0", "turn 1", "turn 2", "turn 3", "the gist")
	call(t, w.alice, "share_facts", map[string]any{"fact_ids": []string{other[0]}, "to": "one"})
	v, _ = getSession(t, w, "alice-token", distill("one"), "")
	if len(v.Before)+len(v.After) != 0 {
		t.Errorf("a distillation of two sessions by distill_facts = %+v", v)
	}

	across := distilled("two sessions", "", ids[0], other[0])
	v, _ = getSession(t, w, "alice-token", across, "")
	if len(v.Before)+len(v.After) != 0 {
		t.Errorf("a distillation of two sessions = %+v", v)
	}
}

// share_show returns the session on request, and only then.
func TestShareShowContext(t *testing.T) {
	w := newFactAPIWorld(t)
	ids := seedSession(t, w, "s", 3)
	var out struct {
		ID      string               `json:"id"`
		Session *sharing.SessionView `json:"session"`
	}
	if err := json.Unmarshal([]byte(call(t, w.alice, "share_show", map[string]any{"fact_id": ids[1], "context": 1})), &out); err != nil {
		t.Fatal(err)
	}
	if out.ID != ids[1] || out.Session == nil {
		t.Fatalf("share_show with context = %+v", out)
	}
	wantTurns(t, "before", out.Session.Before, "turn 0")
	wantTurns(t, "after", out.Session.After, "turn 2")
	if got := call(t, w.alice, "share_show", map[string]any{"fact_id": ids[1]}); strings.Contains(got, `"session"`) {
		t.Errorf("share_show without context carries a session: %s", got)
	}
}
