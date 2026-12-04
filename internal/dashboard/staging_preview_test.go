package dashboard

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/sharing"
	"github.com/second-moment-ai/shmem/internal/staging"
	"github.com/second-moment-ai/shmem/internal/types"
)

// previewServer stands in for the shmem server: share_show for a
// nomination id answers with the real preview (staging.PreviewNomination,
// what the tool itself runs) in the tool's JSON shape, so these tests
// read what would ship end to end rather than a canned string.
func previewServer(t *testing.T, root, dbPath string) {
	t.Helper()
	orig := callShareTool
	t.Cleanup(func() { callShareTool = orig })
	callShareTool = func(_ context.Context, tool string, args map[string]any, _ any) (string, error) {
		if tool != "share_show" {
			return "", errors.New("unexpected tool " + tool)
		}
		id, _ := args["fact_id"].(string)
		p, err := staging.PreviewNomination(root, dbPath, id, "alice", "test")
		if err != nil {
			return "", errors.New(`calling "share_show" returned error: ` + err.Error())
		}
		facts := []map[string]any{}
		for _, f := range p.Facts {
			facts = append(facts, map[string]any{"id": string(f.ID), "content": f.Content, "source": string(f.Source),
				"call": sharing.IsToolCall(f) || types.IsSubagentReport(f)})
		}
		out := map[string]any{
			"kind": "nomination", "id": p.ID, "title": p.Title, "status": p.Status,
			"distilled": p.Distilled, "source_count": p.SourceCount, "facts": facts,
		}
		if p.NarratedWhy != "" {
			out["narrated_why"] = p.NarratedWhy
		}
		if len(p.Dropped) > 0 {
			out["dropped"] = p.Dropped
		}
		b, _ := json.Marshal(out)
		return string(b), nil
	}
}

// A nomination's card reads what sharing it would publish, not the facts
// it came from: a tool call ships as its call line with the output left
// out, a narration ships its minted text, and a fact a drop rule blocks
// is named rather than shown as shipping.
func TestStagingPreviewShowsWhatShips(t *testing.T) {
	srv, _ := setupDashboardTest(t)
	root := t.TempDir()
	t.Setenv("SHMEM_ROOT", root)
	t.Setenv("HOME", root)
	remote, _ := json.Marshal(map[string]any{
		"version": 1, "default": "origin",
		"remotes": map[string]any{"origin": map[string]any{"url": "https://memory.example.com/mcp", "token": "t"}},
	})
	if err := os.WriteFile(filepath.Join(root, "remotes.json"), remote, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".shmemignore"), []byte("d/launch-codes/\n"), 0600); err != nil {
		t.Fatal(err)
	}

	dbPath := filepath.Join(t.TempDir(), "db")
	memDB, err := db.Open(dbPath, llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	mk := func(content string, src types.Source) string {
		id, err := memDB.InsertFact(types.Fact{ID: types.NewFactID(), Content: content, Source: src,
			Timestamp: time.Now(), CallerUser: "alice"})
		if err != nil {
			t.Fatal(err)
		}
		return string(id)
	}
	const toolOutput = "## Goals\nThe whole section the tool echoed back, which must not ship."
	ask := mk("write up the plan for the widget launch", types.SourceUser)
	call := mk("[mcp__docs__update] {\"doc\":\"plan\",\"content\":\"## Goals\"}\n"+toolOutput, types.SourceTool)
	secret := mk("the launch-codes are in the vault", types.SourceUser)
	narration := mk("Alice drafted the widget launch plan and published it as a doc.", types.SourceLLM)
	memDB.Save()
	memDB.Close()

	ib, err := staging.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range []staging.Item{
		{ID: "n-span", Title: "launch plan", Summary: "the evaluator's reason", Rule: "default", Target: "team",
			SourceIDs: []string{ask, call, secret}},
		{ID: "n-narr", Title: "launch plan, narrated", Rule: "default", Target: "team",
			SourceIDs: []string{ask, call}, ShipIDs: []string{narration}, Form: staging.FormNarrate,
			NarratedWhy: "the span is mostly tool output"},
	} {
		if _, err := ib.Add(it); err != nil {
			t.Fatal(err)
		}
	}
	ib.Close()
	previewServer(t, root, dbPath)

	get := func(id string) (int, nominationPreview, string) {
		req := httptest.NewRequest(http.MethodGet, "/api/staging/preview?id="+id, nil)
		rec := httptest.NewRecorder()
		srv.mux.ServeHTTP(rec, req)
		var p nominationPreview
		if rec.Code == http.StatusOK {
			if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
				t.Fatalf("%s: %v in %s", id, err, rec.Body.String())
			}
		}
		return rec.Code, p, rec.Body.String()
	}

	// A raw span: the tool call collapses, the dropped fact is named.
	code, p, body := get("n-span")
	if code != http.StatusOK {
		t.Fatalf("n-span: %d %s", code, body)
	}
	if p.Distilled || p.SourceCount != 3 {
		t.Errorf("n-span: distilled=%v source_count=%d, want a raw span of 3", p.Distilled, p.SourceCount)
	}
	if len(p.Facts) != 2 || p.Facts[0].ID != ask || p.Facts[1].ID != call {
		t.Fatalf("n-span facts = %+v, want the ask and the call", p.Facts)
	}
	if p.Facts[0].Source != "user" || p.Facts[1].Source != "tool" {
		t.Errorf("n-span sources = %q, %q; want user, tool", p.Facts[0].Source, p.Facts[1].Source)
	}
	if p.Facts[0].Call == nil || *p.Facts[0].Call || p.Facts[1].Call == nil || !*p.Facts[1].Call {
		t.Errorf("n-span call flags = %v, %v; want false, true", p.Facts[0].Call, p.Facts[1].Call)
	}
	if want := "[mcp__docs__update] {\"doc\":\"plan\",\"content\":\"## Goals\"}\n" + sharing.ToolOutputOmitted; p.Facts[1].Content != want {
		t.Errorf("n-span tool fact = %q, want %q", p.Facts[1].Content, want)
	}
	if strings.Contains(body, "must not ship") {
		t.Errorf("n-span preview carries the tool's output: %s", body)
	}
	if len(p.Dropped) != 1 || p.Dropped[0] != secret || strings.Contains(body, "in the vault") {
		t.Errorf("n-span dropped = %v, want only %s named and its text withheld; body %s", p.Dropped, secret, body)
	}

	// A narration: the minted text, never the sources it was written from.
	code, p, body = get("n-narr")
	if code != http.StatusOK {
		t.Fatalf("n-narr: %d %s", code, body)
	}
	if !p.Distilled || p.NarratedWhy != "the span is mostly tool output" || p.SourceCount != 2 {
		t.Errorf("n-narr: distilled=%v why=%q source_count=%d", p.Distilled, p.NarratedWhy, p.SourceCount)
	}
	if len(p.Facts) != 1 || p.Facts[0].ID != narration || p.Facts[0].Content != "Alice drafted the widget launch plan and published it as a doc." {
		t.Errorf("n-narr facts = %+v, want the one minted fact", p.Facts)
	}
	if strings.Contains(body, "write up the plan") || strings.Contains(body, "mcp__docs__update") {
		t.Errorf("n-narr preview carries its sources: %s", body)
	}
	if !strings.Contains(body, `"dropped":[]`) {
		t.Errorf("n-narr: want an empty dropped list, got %s", body)
	}

	// Only nomination ids: share_show reads anything else as a fact.
	if code, _, _ := get(ask); code != http.StatusBadRequest {
		t.Errorf("a fact id: got %d, want 400", code)
	}
	// The server's refusal is passed on, without the transport's prefix.
	if code, _, body := get("n-nope"); code != http.StatusBadGateway || strings.Contains(body, "returned error") {
		t.Errorf("a missing nomination: got %d %s, want 502 with the server's message", code, body)
	}
}

// The preview is a sharing view: with no server it refuses like the rest.
func TestStagingPreviewNeedsAServer(t *testing.T) {
	srv, _ := setupDashboardTest(t)
	t.Setenv("SHMEM_ROOT", t.TempDir())
	req := httptest.NewRequest(http.MethodGet, "/api/staging/preview?id=n-1", nil)
	rec := httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Errorf("no remote: got %d %s, want 403", rec.Code, rec.Body.String())
	}
}
