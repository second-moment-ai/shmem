package mcpserver

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/second-moment-ai/shmem/internal/types"
)

func TestParseMetaFilter(t *testing.T) {
	// Decode from JSON, as the MCP SDK hands the tool its arguments.
	var raw map[string]any
	if err := json.Unmarshal([]byte(`{"branch": "dev", "thread": ["t1", "t2"]}`), &raw); err != nil {
		t.Fatal(err)
	}
	m, err := ParseMetaFilter(raw)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := fmt.Sprint(m["branch"], m["thread"]), "[dev] [t1 t2]"; got != want {
		t.Errorf("got %s, want %s", got, want)
	}

	if m, err := ParseMetaFilter(nil); err != nil || m != nil {
		t.Errorf("nil input: got %v, %v; want no filter", m, err)
	}

	for _, bad := range []string{
		`{"branch": 3}`,
		`{"thread": ["t1", 2]}`,
		`{"thread": []}`,
		`{"": "x"}`,
	} {
		var raw map[string]any
		if err := json.Unmarshal([]byte(bad), &raw); err != nil {
			t.Fatal(err)
		}
		if _, err := ParseMetaFilter(raw); err == nil {
			t.Errorf("ParseMetaFilter(%s) = nil error, want one", bad)
		}
	}
}

// recall_memory and ask_memory read the filter from the request scope; a
// recall scoped to one thread returns that thread's facts and no others.
func TestRecallMemory_MetaFilter(t *testing.T) {
	closeCachesOnCleanup(t)
	t.Setenv("SHMEM_DB_PATH", t.TempDir())
	l := newTestLLM()
	facts := []BatchAddFact{
		{Content: "deploy plan for the dev branch", Metadata: map[string]string{"branch": "dev", "thread": "t1"}},
		{Content: "deploy rollback discussion", Metadata: map[string]string{"branch": "dev", "thread": "t2"}},
		{Content: "deploy checklist for main", Metadata: map[string]string{"branch": "main", "thread": "t3"}},
		{Content: "deploy notes with no tags"},
	}
	if out, err := AddMemoryBatch(l, RequestScope{}, facts, types.CallerIdentity{}); err != nil || out.Stored != len(facts) {
		t.Fatalf("AddMemoryBatch: %+v, %v", out, err)
	}

	scope := RequestScope{Meta: types.MetaFilter{"thread": {"t1", "t2"}}}
	res, err := RecallMemory(l, scope, "deploy", 10, 0, 0, "", "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"deploy plan for the dev branch", "deploy rollback discussion"} {
		if !strings.Contains(res, want) {
			t.Errorf("result missing %q:\n%s", want, res)
		}
	}
	for _, unwanted := range []string{"checklist for main", "no tags"} {
		if strings.Contains(res, unwanted) {
			t.Errorf("result includes %q:\n%s", unwanted, res)
		}
	}

	res, err = RecallMemory(l, RequestScope{Meta: types.MetaFilter{"user": {"nobody"}}}, "deploy", 10, 0, 0, "", "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res, "No relevant memories found") {
		t.Errorf("unmatched filter: got\n%s", res)
	}
}

// list_facts_since reads the filter from the request scope and applies it
// before the limit: has_more and next_since page through matching facts only.
func TestListFactsSince_MetaFilter(t *testing.T) {
	closeCachesOnCleanup(t)
	t.Setenv("SHMEM_DB_PATH", t.TempDir())
	l := newTestLLM()
	facts := []BatchAddFact{
		{Content: "first on thread one", Timestamp: "2026-03-01T00:00:00Z", Metadata: map[string]string{"thread": "t1"}},
		{Content: "untagged in between", Timestamp: "2026-03-01T00:01:00Z"},
		{Content: "on thread two", Timestamp: "2026-03-01T00:02:00Z", Metadata: map[string]string{"thread": "t2"}},
		{Content: "second on thread one", Timestamp: "2026-03-01T00:03:00Z", Metadata: map[string]string{"thread": "t1"}},
	}
	if out, err := AddMemoryBatch(l, RequestScope{}, facts, types.CallerIdentity{}); err != nil || out.Stored != len(facts) {
		t.Fatalf("AddMemoryBatch: %+v, %v", out, err)
	}

	scope := RequestScope{Meta: types.MetaFilter{"thread": {"t1"}}}
	out, err := ListFactsSince(l, scope, "2026-02-28T00:00:00Z", nil, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Facts) != 1 || out.Facts[0].Content != "first on thread one" || !out.HasMore {
		t.Fatalf("first page: %+v", out)
	}
	out, err = ListFactsSince(l, scope, out.NextSince, nil, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Facts) != 1 || out.Facts[0].Content != "second on thread one" {
		t.Fatalf("second page: %+v", out)
	}
	// A full page reports has_more conservatively; the next call is empty.
	out, err = ListFactsSince(l, scope, out.NextSince, nil, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Facts) != 0 || out.HasMore {
		t.Fatalf("third page: %+v", out)
	}

	// Paging by arrival applies the same filter.
	zero := int64(0)
	out, err = ListFactsSince(l, scope, "1970-01-01T00:00:00Z", &zero, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Facts) != 2 || out.NextSeq == nil {
		t.Fatalf("by arrival: %+v", out)
	}
	for _, f := range out.Facts {
		if f.Metadata["thread"] != "t1" {
			t.Errorf("by arrival: fact %q is not on thread one", f.Content)
		}
	}

	out, err = ListFactsSince(l, RequestScope{}, "2026-02-28T00:00:00Z", nil, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Facts) != len(facts) {
		t.Errorf("unfiltered: got %d facts, want %d", len(out.Facts), len(facts))
	}
}
