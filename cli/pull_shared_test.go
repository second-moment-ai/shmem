package cli

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	stdsync "sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/types"
)

// `shmem pull --project OWNER/NAME` for another account's project must
// store what the shared-project sweep stores: replicas placed under the
// full ref, never under the bare NAME the server tags them with (a bare
// row collides with a local project and pins the replica against the
// owner's retractions).

type sharedStubCalls struct {
	mu                 stdsync.Mutex
	listFactsProjects  []string
	membershipProjects []string
}

func (c *sharedStubCalls) snapshot() (facts, memberships []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.listFactsProjects), slices.Clone(c.membershipProjects)
}

// stubSharedServer authenticates as account and serves facts, all
// members of ref, through both the membership stream and the plain
// fact listing (tagged with the bare project name, as the server does).
func stubSharedServer(t *testing.T, account, ref, bareName string, facts []types.Fact) (*sharedStubCalls, string) {
	t.Helper()
	calls := &sharedStubCalls{}
	srv := mcp.NewServer(&mcp.Implementation{Name: "stub", Version: "test"}, nil)

	mcp.AddTool(srv, &mcp.Tool{Name: "whoami"}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: account}}}, nil, nil
	})
	mcp.AddTool(srv, &mcp.Tool{Name: "list_facts_since"}, func(_ context.Context, _ *mcp.CallToolRequest, in listSinceArgs) (*mcp.CallToolResult, any, error) {
		calls.mu.Lock()
		calls.listFactsProjects = append(calls.listFactsProjects, in.Project)
		calls.mu.Unlock()
		page := make([]types.Fact, 0, len(facts))
		for _, f := range facts {
			f.Project = bareName
			page = append(page, f)
		}
		return &mcp.CallToolResult{
			StructuredContent: map[string]any{"facts": page, "has_more": false},
			Content:           []mcp.Content{&mcp.TextContent{Text: "ok"}},
		}, nil, nil
	})
	type listMembershipsArgs struct {
		Since   string `json:"since"`
		Limit   int    `json:"limit,omitempty"`
		Project string `json:"project,omitempty"`
	}
	mcp.AddTool(srv, &mcp.Tool{Name: "list_memberships_since"}, func(_ context.Context, _ *mcp.CallToolRequest, in listMembershipsArgs) (*mcp.CallToolResult, any, error) {
		calls.mu.Lock()
		calls.membershipProjects = append(calls.membershipProjects, in.Project)
		calls.mu.Unlock()
		var rows []store.Membership
		if in.Project == ref {
			for _, f := range facts {
				rows = append(rows, store.Membership{FactID: f.ID, Project: bareName, Actor: f.OwnerUser, TS: f.Timestamp})
			}
		}
		return &mcp.CallToolResult{
			StructuredContent: map[string]any{"memberships": rows, "has_more": false},
			Content:           []mcp.Content{&mcp.TextContent{Text: "ok"}},
		}, nil, nil
	})
	type getFactsArgs struct {
		FactIDs []string `json:"fact_ids"`
		Project string   `json:"project,omitempty"`
	}
	mcp.AddTool(srv, &mcp.Tool{Name: "get_facts"}, func(_ context.Context, _ *mcp.CallToolRequest, in getFactsArgs) (*mcp.CallToolResult, any, error) {
		var out []types.Fact
		for _, f := range facts {
			if slices.Contains(in.FactIDs, string(f.ID)) {
				f.Project = bareName
				out = append(out, f)
			}
		}
		return &mcp.CallToolResult{
			StructuredContent: map[string]any{"facts": out},
			Content:           []mcp.Content{&mcp.TextContent{Text: "ok"}},
		}, nil, nil
	})

	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, nil)
	ts := httptest.NewServer(handler)
	t.Cleanup(ts.Close)
	return calls, ts.URL
}

func ownedFacts(owner string, n int) []types.Fact {
	facts := makeRemoteFacts(n, time.Now().Add(-time.Hour).Truncate(time.Second))
	for i := range facts {
		facts[i].CallerUser = owner
		facts[i].OwnerUser = owner
	}
	return facts
}

func openPullTestDB(t *testing.T) *db.MemoryDB {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("SHMEM_TREE_PATH", dir)
	memDB, err := db.Open(dir, llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = memDB.Close() })
	return memDB
}

func membershipProjects(t *testing.T, memDB *db.MemoryDB, id types.FactID) []string {
	t.Helper()
	ms, err := memDB.Store.MembershipsOf(id)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, m := range ms {
		out = append(out, m.Project)
	}
	slices.Sort(out)
	return out
}

func TestPullProject_ForeignRefStoresQualifiedReplicas(t *testing.T) {
	facts := ownedFacts("sparks", 3)
	calls, url := stubSharedServer(t, "dan", "sparks/shmem", "shmem", facts)
	configureRemote(t, url)
	memDB := openPullTestDB(t)

	if err := runPullShared("", 10*time.Second, "sparks/shmem"); err != nil {
		t.Fatalf("pull --project sparks/shmem: %v", err)
	}

	for _, f := range facts {
		got, err := memDB.Store.Get(f.ID)
		if err != nil || got == nil {
			t.Fatalf("fact %s not pulled (err=%v)", f.ID, err)
		}
		if ms := membershipProjects(t, memDB, f.ID); !slices.Equal(ms, []string{"sparks/shmem"}) {
			t.Errorf("fact %s memberships = %v, want [sparks/shmem]", f.ID, ms)
		}
		if via := got.Metadata[store.ViaKey]; via != store.ViaSweep {
			t.Errorf("fact %s via = %q, want %q (a refcounted replica)", f.ID, via, store.ViaSweep)
		}
		if got.OwnerUser != "sparks" {
			t.Errorf("fact %s owner = %q, want sparks", f.ID, got.OwnerUser)
		}
	}
	if listed, _ := calls.snapshot(); len(listed) != 0 {
		t.Errorf("a foreign ref went through the bare-tagged fact listing: %v", listed)
	}
}

// A fact already held locally (from an earlier pull) gains the
// qualified membership, not a bare one.
func TestPullProject_ForeignRefAlreadyLocalGetsQualifiedMembership(t *testing.T) {
	facts := ownedFacts("sparks", 2)
	_, url := stubSharedServer(t, "dan", "sparks/shmem", "shmem", facts)
	configureRemote(t, url)
	memDB := openPullTestDB(t)
	if _, err := memDB.InsertFact(facts[0]); err != nil {
		t.Fatal(err)
	}

	if err := runPullShared("", 10*time.Second, "sparks/shmem"); err != nil {
		t.Fatalf("pull --project sparks/shmem: %v", err)
	}
	for _, f := range facts {
		if ms := membershipProjects(t, memDB, f.ID); !slices.Equal(ms, []string{"sparks/shmem"}) {
			t.Errorf("fact %s memberships = %v, want [sparks/shmem]", f.ID, ms)
		}
	}
}

// A ref naming the caller's own account is the caller's own project:
// it takes the plain project pull, unchanged.
func TestPullProject_OwnRefTakesPlainPull(t *testing.T) {
	facts := ownedFacts("dan", 2)
	calls, url := stubSharedServer(t, "dan", "dan/notes", "notes", facts)
	configureRemote(t, url)
	memDB := openPullTestDB(t)

	if err := runPullShared("", 10*time.Second, "dan/notes"); err != nil {
		t.Fatalf("pull --project dan/notes: %v", err)
	}
	listed, swept := calls.snapshot()
	if !slices.Equal(listed, []string{"dan/notes"}) {
		t.Errorf("fact listing calls = %v, want one for dan/notes", listed)
	}
	if len(swept) != 0 {
		t.Errorf("own ref was swept as a foreign space: %v", swept)
	}
	for _, f := range facts {
		got, _ := memDB.Store.Get(f.ID)
		if got == nil {
			t.Fatalf("fact %s not pulled", f.ID)
		}
		if via := got.Metadata[store.ViaKey]; via != "" {
			t.Errorf("own fact stamped as a replica (via=%q)", via)
		}
		if ms := membershipProjects(t, memDB, f.ID); !slices.Equal(ms, []string{"notes"}) {
			t.Errorf("fact %s memberships = %v, want [notes]", f.ID, ms)
		}
	}
}

func TestIsForeignRef(t *testing.T) {
	for _, c := range []struct {
		ref, account string
		want         bool
	}{
		{"sparks/shmem", "dan", true},
		{"dan/shmem", "dan", false},
		{"dan@secondmoment.ai/shmem", "dan@secondmoment.ai", false},
		{"shmem", "dan", false},
		{"sparks/shmem", "", true}, // account unknown: an explicit owner is taken as foreign
		{"/shmem", "dan", false},
		{"sparks/", "dan", false},
	} {
		if got := isForeignRef(c.ref, c.account); got != c.want {
			t.Errorf("isForeignRef(%q, %q) = %v, want %v", c.ref, c.account, got, c.want)
		}
	}
}
