package sharing_test

import (
	"bytes"
	"context"
	"encoding/json"
	"github.com/second-moment-ai/shmem/internal/accountdb"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/permissions"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/remotes"
	"github.com/second-moment-ai/shmem/internal/shares"
	"github.com/second-moment-ai/shmem/internal/sharing"
	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/sync"
	"github.com/second-moment-ai/shmem/internal/types"
	"github.com/second-moment-ai/shmem/mcpserver"
	"github.com/second-moment-ai/shmem/serverauth/keysfile"
)

// End-to-end sharing propagation (#513): a real multi-tenant mcpserver
// behind httptest, an owner and a subscriber each with their own local
// root, talking the real wire. Covers what the unit tests on either
// side cannot: that a delete reaches the server (the ids/fact_ids
// mismatch) and that the unshare event a delete writes is the one the
// subscriber's sweep consumes.

// e2eClient is one user's machine: a local root pointed at the shared
// test server under that user's token.
type e2eClient struct {
	user, root string
}

// use points the ambient environment (which Publisher, remotes, and
// the sync layer all read) at this client's machine.
func (c e2eClient) use(t *testing.T) {
	t.Helper()
	t.Setenv("SHMEM_ROOT", c.root)
	t.Setenv("HOME", c.root)
	t.Setenv("SHMEM_CALLER_USER", c.user)
}

func (c e2eClient) publisher(t *testing.T) sharing.Publisher {
	c.use(t)
	return sharing.Publisher{Root: c.root, DBPath: projects.GetActiveDBPath(), ActorUser: c.user, ActorAgent: "test"}
}

// has reports whether the client's local store holds the fact.
func (c e2eClient) has(t *testing.T, id types.FactID) bool {
	t.Helper()
	c.use(t)
	memDB, err := db.Open(projects.GetActiveDBPath(), llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer memDB.Close()
	f, err := memDB.Store.Get(id)
	return err == nil && f != nil
}

// spaces lists the projects the client's local store places the fact in.
func (c e2eClient) spaces(t *testing.T, id types.FactID) []string {
	t.Helper()
	c.use(t)
	memDB, err := db.Open(projects.GetActiveDBPath(), llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer memDB.Close()
	ms, err := memDB.Store.MembershipsOf(id)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, m := range ms {
		out = append(out, m.Project)
	}
	return out
}

// sweep runs the client's shared-project sweep, as a read would.
func (c e2eClient) sweep(t *testing.T) {
	t.Helper()
	c.use(t)
	memDB, err := db.Open(projects.GetActiveDBPath(), llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer memDB.Close()
	synced, closeSync := sync.OpenHosted(memDB, "")
	if synced == nil {
		t.Fatal("no hosted remote configured")
	}
	defer closeSync()
	time.Sleep(5 * time.Millisecond) // clear the debounce (SHMEM_SWEEP_INTERVAL=1ms)
	synced.SweepSharedProjects(context.Background())
}

// e2eWorld is alice owning the space "team", shared with bob at perms.
type e2eWorld struct {
	serverRoot, aliceServerRoot string
	alice, bob                  e2eClient
	fact                        types.FactID
	failDeletes                 *atomic.Bool  // the server refuses delete_memory
	hideTotals                  *atomic.Bool  // the server omits project_total, like an older one
	fullListings                *atomic.Int64 // list_memberships_since calls from the start of a stream
	failFullListings            *atomic.Bool  // the server fails those calls
}

var sinceArg = regexp.MustCompile(`"since":"([^"]+)"`)

// isFullListing reports whether a request body is a
// list_memberships_since call reading a stream from its start.
func isFullListing(body []byte) bool {
	if !bytes.Contains(body, []byte(`"list_memberships_since"`)) {
		return false
	}
	m := sinceArg.FindSubmatch(body)
	if m == nil {
		return false
	}
	ts, err := time.Parse(time.RFC3339Nano, string(m[1]))
	return err == nil && ts.Unix() == 0
}

// totalsHidingWriter renames project_total in responses (same length,
// so framing stays valid), making the server look like one that
// predates it.
type totalsHidingWriter struct{ http.ResponseWriter }

func (w totalsHidingWriter) Write(b []byte) (int, error) {
	return w.ResponseWriter.Write(bytes.ReplaceAll(b, []byte(`project_total`), []byte(`project_totaX`)))
}

func (w totalsHidingWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func newE2EWorld(t *testing.T, perms string) e2eWorld {
	t.Helper()
	t.Setenv("SHMEM_SWEEP_INTERVAL", "1ms")
	t.Setenv("SHMEM_SHARING", "on")

	serverRoot := t.TempDir()
	w := e2eWorld{
		serverRoot:      serverRoot,
		aliceServerRoot: filepath.Join(serverRoot, "users", "alice"),
		alice:           e2eClient{user: "alice", root: t.TempDir()},
		bob:             e2eClient{user: "bob", root: t.TempDir()},
	}
	// The server's cached stores run an idle ranking backfill that writes
	// into serverRoot; stop them before the temp dirs are removed.
	t.Cleanup(mcpserver.ResetCacheForTests)
	bobServerRoot := filepath.Join(serverRoot, "users", "bob")
	for _, d := range []string{w.aliceServerRoot, bobServerRoot} {
		if err := os.MkdirAll(d, 0700); err != nil {
			t.Fatal(err)
		}
	}
	keys, _ := json.Marshal(keysfile.File{Keys: map[string]keysfile.Entry{
		"sk-alice": {User: "alice", Root: w.aliceServerRoot},
		"sk-bob":   {User: "bob", Root: bobServerRoot},
	}})
	keysPath := filepath.Join(serverRoot, "keys.json")
	if err := os.WriteFile(keysPath, keys, 0600); err != nil {
		t.Fatal(err)
	}
	mcpserver.SetServerRoot(serverRoot)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	handler := mcpserver.NewHTTPHandler(ctx, mcpserver.NewServer(llm.NewMockLLM(), "test", true), "streamable-http", "", keysPath, "test")
	w.failDeletes, w.hideTotals, w.failFullListings = &atomic.Bool{}, &atomic.Bool{}, &atomic.Bool{}
	w.fullListings = &atomic.Int64{}
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.Body != nil {
			body, _ := io.ReadAll(r.Body)
			if w.failDeletes.Load() && bytes.Contains(body, []byte(`"delete_memory"`)) {
				http.Error(rw, "injected delete failure", http.StatusInternalServerError)
				return
			}
			if isFullListing(body) {
				w.fullListings.Add(1)
				if w.failFullListings.Load() {
					http.Error(rw, "injected listing failure", http.StatusInternalServerError)
					return
				}
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
		}
		if w.hideTotals.Load() {
			rw = totalsHidingWriter{rw}
		}
		handler.ServeHTTP(rw, r)
	}))
	t.Cleanup(srv.Close)

	for _, c := range []struct {
		client e2eClient
		token  string
	}{{w.alice, "sk-alice"}, {w.bob, "sk-bob"}} {
		c.client.use(t)
		if err := remotes.Add("hosted", srv.URL, c.token); err != nil {
			t.Fatal(err)
		}
	}

	// alice writes a fact (pushed to her server root, as capture does)
	// and shares it into her space "team".
	w.alice.use(t)
	memDB, err := db.Open(projects.GetActiveDBPath(), llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	synced, closeSync := sync.OpenHosted(memDB, "")
	w.fact, err = synced.InsertFact(types.Fact{
		ID: types.NewFactID(), Content: "the burst clamp used Refill instead of Burst",
		Source: types.SourceUser, Timestamp: time.Now(), CallerUser: "alice",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := synced.FlushPending(context.Background()); err != nil {
		t.Fatalf("push: %v", err)
	}
	closeSync()
	memDB.Save()
	memDB.Close()
	if _, err := w.alice.publisher(t).Share([]string{string(w.fact)}, "team"); err != nil {
		t.Fatalf("share: %v", err)
	}

	// Grant bob access, on the server (authoritative) and in alice's
	// local mirror (what makes "team" an audience-bearing space to her).
	if err := permissions.CreateGroup(serverRoot, "alice", "team"); err != nil {
		t.Fatal(err)
	}
	if err := permissions.InviteToGroup(serverRoot, "alice", "alice/team", "bob"); err != nil {
		t.Fatal(err)
	}
	if err := permissions.AcceptInvitation(serverRoot, "bob", "alice/team"); err != nil {
		t.Fatal(err)
	}
	grant := &permissions.ProjectPermissions{Owner: "alice", Grants: []permissions.Grant{{Group: "alice/team", Perms: perms}}}
	w.alice.use(t)
	localTeam, err := projects.GetProjectPath("team")
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{filepath.Join(w.aliceServerRoot, "projects", "team"), localTeam} {
		if err := permissions.SaveProjectPermissions(p, grant); err != nil {
			t.Fatal(err)
		}
	}

	w.bob.sweep(t)
	if !w.bob.has(t, w.fact) {
		t.Fatal("setup: bob's sweep did not pull the shared fact")
	}
	return w
}

// serverState reports whether alice's server root still places
// the fact in "team", and whether it still holds the fact's bytes.
func (w e2eWorld) serverState(t *testing.T) (inSpace, hasBytes bool) {
	t.Helper()
	memDB, err := db.Open(filepath.Join(w.aliceServerRoot, "db"), llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer memDB.Close()
	ms, err := memDB.Store.MembershipsOf(w.fact)
	if err != nil {
		t.Fatal(err)
	}
	inSpace = slices.ContainsFunc(ms, func(m store.Membership) bool { return m.Project == "team" })
	f, err := memDB.Store.Get(w.fact)
	return inSpace, err == nil && f != nil
}

func TestDelete_OwnerDeleteRevokesSubscriberCopy(t *testing.T) {
	w := newE2EWorld(t, permissions.PermRead)

	res, err := w.alice.publisher(t).Delete([]string{string(w.fact)})
	if err != nil {
		t.Fatalf("delete: %v", err)
	}
	if !slices.Equal(res.Deleted, []string{string(w.fact)}) || !slices.Equal(res.Retracted["team"], []string{string(w.fact)}) {
		t.Fatalf("delete result = %+v, want the fact retracted from team and deleted", res)
	}
	if w.alice.has(t, w.fact) {
		t.Error("alice still holds the fact she deleted")
	}
	if inSpace, hasBytes := w.serverState(t); inSpace || hasBytes {
		t.Errorf("server after owner delete: inSpace=%v hasBytes=%v, want both false", inSpace, hasBytes)
	}

	w.bob.sweep(t)
	if w.bob.has(t, w.fact) {
		t.Error("bob's next sweep kept the copy of a fact its owner deleted")
	}
}

func TestDelete_ReadOnlySubscriberCannotRetract(t *testing.T) {
	w := newE2EWorld(t, permissions.PermRead)

	res, err := w.bob.publisher(t).Delete([]string{string(w.fact)})
	if err != nil {
		t.Fatalf("delete: %v", err)
	}
	if len(res.Deleted) != 0 || !slices.Equal(res.Kept[string(w.fact)], []string{"alice/team"}) {
		t.Fatalf("delete result = %+v, want the fact kept for its read-only space", res)
	}
	if !w.bob.has(t, w.fact) {
		t.Error("bob's copy was deleted though the next sweep would restore it")
	}
	if inSpace, _ := w.serverState(t); !inSpace {
		t.Error("a read-only subscriber's delete retracted the fact from alice's space")
	}
}

func TestDelete_WriterRetractsFromSpaceButNotOwnersRoot(t *testing.T) {
	w := newE2EWorld(t, permissions.PermRW)

	res, err := w.bob.publisher(t).Delete([]string{string(w.fact)})
	if err != nil {
		t.Fatalf("delete: %v", err)
	}
	if !slices.Equal(res.Deleted, []string{string(w.fact)}) || !slices.Equal(res.Retracted["alice/team"], []string{string(w.fact)}) {
		t.Fatalf("delete result = %+v, want the fact retracted from alice/team and deleted", res)
	}
	if w.bob.has(t, w.fact) {
		t.Error("bob still holds the fact he deleted")
	}
	inSpace, hasBytes := w.serverState(t)
	if inSpace {
		t.Error("a writer's delete did not retract the fact from the space")
	}
	if !hasBytes {
		t.Error("a writer's delete removed the fact from its owner's root")
	}
}

// countIn counts the facts bob's store holds in space.
func (c e2eClient) countIn(t *testing.T, space string) int {
	t.Helper()
	c.use(t)
	memDB, err := db.Open(projects.GetActiveDBPath(), llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer memDB.Close()
	ids, err := memDB.Store.FactIDsInProjects([]string{space})
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) == 0 {
		t.Fatalf("setup: no facts in %s", space)
	}
	return len(ids)
}

// lostSpaces reads the lost spaces bob's sync state has recorded.
func (c e2eClient) lostSpaces(t *testing.T) []sync.LostSpace {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(c.root, ".sync", "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	var st sync.State
	if err := json.Unmarshal(data, &st); err != nil {
		t.Fatal(err)
	}
	return st.LostSpaces
}

// setGrant rewrites alice's server-side grant on "team" (nil revokes).
func (w e2eWorld) setGrant(t *testing.T, grants []permissions.Grant) {
	t.Helper()
	if err := permissions.SaveProjectPermissions(filepath.Join(w.aliceServerRoot, "projects", "team"),
		&permissions.ProjectPermissions{Owner: "alice", Grants: grants}); err != nil {
		t.Fatal(err)
	}
}

// Losing read access to a space drops the local copies it brought in:
// keeping them would outlive the access that let them in. Regaining
// access re-pulls the space from the start.
func TestSweep_RevokedAccessDropsLocalCopies(t *testing.T) {
	w := newE2EWorld(t, permissions.PermRead)
	held := w.bob.countIn(t, "alice/team")

	w.setGrant(t, nil)
	w.bob.sweep(t)
	if w.bob.has(t, w.fact) {
		t.Fatal("bob kept a copy from a space he can no longer read")
	}
	// The drop usually happens in a background sweep, so it is recorded
	// for `shmem admin status` to explain.
	lost := w.bob.lostSpaces(t)
	if len(lost) != 1 || lost[0].Space != "alice/team" || lost[0].Removed != held {
		t.Errorf("recorded lost spaces = %+v, want alice/team with %d facts removed", lost, held)
	}

	w.setGrant(t, []permissions.Grant{{Group: "alice/team", Perms: permissions.PermRead}})
	w.bob.sweep(t)
	if !w.bob.has(t, w.fact) {
		t.Error("regaining access did not re-pull the space")
	}
	if lost := w.bob.lostSpaces(t); len(lost) != 0 {
		t.Errorf("lost spaces after regaining access = %+v, want none", lost)
	}
}

// A subscriber's OWN fact placed in a space they lose access to leaves
// the space locally but is never deleted: the refcount rule only
// removes replicas.
func TestSweep_RevokedAccessKeepsOwnFacts(t *testing.T) {
	w := newE2EWorld(t, permissions.PermRW)

	w.bob.use(t)
	memDB, err := db.Open(projects.GetActiveDBPath(), llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	own, err := memDB.InsertFact(types.Fact{
		ID: types.NewFactID(), Content: "bob's own note in alice's space",
		Source: types.SourceUser, Timestamp: time.Now(), CallerUser: "bob",
	})
	if err != nil {
		t.Fatal(err)
	}
	memDB.Save()
	memDB.Close()
	if _, err := w.bob.publisher(t).Share([]string{string(own)}, "alice/team"); err != nil {
		t.Fatalf("share into alice/team: %v", err)
	}

	if !slices.Contains(w.bob.spaces(t, own), "alice/team") {
		t.Fatal("setup: bob's own fact has no local membership in alice/team")
	}

	w.setGrant(t, nil)
	w.bob.sweep(t)
	if slices.Contains(w.bob.spaces(t, own), "alice/team") {
		t.Error("bob's own fact still sits in a space he can no longer read")
	}
	if !w.bob.has(t, own) {
		t.Error("losing access to a space deleted bob's own fact")
	}
	if w.bob.has(t, w.fact) {
		t.Error("bob kept alice's fact from a space he can no longer read")
	}
}

// A listing the server marks incomplete (it could not read some
// projects) must not be read as "access revoked": the subscriber keeps
// its copies until a complete listing says otherwise.
func TestSweep_IncompleteListingDropsNothing(t *testing.T) {
	w := newE2EWorld(t, permissions.PermRead)

	if err := projects.WriteAccountStateAt(w.aliceServerRoot, "projects/team/.permissions.json", []byte("{not json")); err != nil {
		t.Fatal(err)
	}
	w.bob.sweep(t)
	if !w.bob.has(t, w.fact) {
		t.Error("bob dropped his copy on an incomplete listing")
	}
}

// capturedInto writes a fact the way capture does inside a project
// directory — a membership in the project, no share act, no ledger
// entry — and pushes it to alice's server root. It reaches bob only
// through the project's grant.
func (w e2eWorld) capturedInto(t *testing.T, project string) types.FactID {
	t.Helper()
	w.alice.use(t)
	memDB, err := db.Open(projects.GetActiveDBPath(), llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer memDB.Close()
	synced, closeSync := sync.OpenHosted(memDB, "")
	defer closeSync()
	id, err := synced.InsertFact(types.Fact{
		ID: types.NewFactID(), Content: "grant-shared note captured in " + project,
		Source: types.SourceUser, Timestamp: time.Now(), CallerUser: "alice", Project: project,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := synced.FlushPending(context.Background()); err != nil {
		t.Fatalf("push: %v", err)
	}
	memDB.Save()
	return id
}

// dropLocalGrantMirror removes alice's local copy of the grant: the
// grant was made from another machine, so only the server knows the
// project is shared.
func (w e2eWorld) dropLocalGrantMirror(t *testing.T) {
	t.Helper()
	w.alice.use(t)
	root := projects.GetShmemRoot()
	const grants = "projects/team/.permissions.json"
	if _, ok, err := projects.ReadAccountStateAt(root, grants); err != nil || !ok {
		t.Fatalf("setup: no local grant mirror to drop: %v, %v", ok, err)
	}
	if err := accountdb.DeleteState(projects.LocationOf(root), accountdb.Account, grants); err != nil {
		t.Fatal(err)
	}
}

// The #514 repro: a project shared by a grant this machine has no
// mirror of. The owner's delete must still reach the subscriber —
// the server, which holds the grant, publishes the retraction.
func TestDelete_GrantOnlyOnServerStillRevokesSubscriberCopy(t *testing.T) {
	w := newE2EWorld(t, permissions.PermRead)
	id := w.capturedInto(t, "team")
	w.bob.sweep(t)
	if !w.bob.has(t, id) {
		t.Fatal("setup: bob's sweep did not pull the grant-shared fact")
	}
	w.dropLocalGrantMirror(t)

	res, err := w.alice.publisher(t).Delete([]string{string(id)})
	if err != nil {
		t.Fatalf("delete: %v", err)
	}
	if !slices.Equal(res.Deleted, []string{string(id)}) {
		t.Fatalf("delete result = %+v, want the fact deleted", res)
	}

	w.bob.sweep(t)
	if w.bob.has(t, id) {
		t.Error("bob kept a copy of a grant-shared fact its owner deleted")
	}
}

// An agent deleting straight through the server (MCP delete_memory,
// no local sharing layer) retracts the same way.
func TestDelete_ServerDeleteMemoryRevokesSubscriberCopy(t *testing.T) {
	w := newE2EWorld(t, permissions.PermRead)
	id := w.capturedInto(t, "team")
	w.bob.sweep(t)
	if !w.bob.has(t, id) {
		t.Fatal("setup: bob's sweep did not pull the grant-shared fact")
	}

	owner := mcpserver.RequestScope{Root: w.aliceServerRoot, User: "alice", Owner: "alice"}
	if _, err := mcpserver.DeleteMemory(llm.NewMockLLM(), owner, []string{string(id), string(w.fact)}); err != nil {
		t.Fatalf("server delete: %v", err)
	}

	w.bob.sweep(t)
	if w.bob.has(t, id) || w.bob.has(t, w.fact) {
		t.Error("bob kept copies of facts deleted on the server")
	}
}

// strayWorld is a space from which two facts were deleted on the
// server with no retraction written (by a server that predates
// retraction on delete): alice's fact, which bob mirrors, and bob's own
// fact that he had shared into the space.
func strayWorld(t *testing.T) (w e2eWorld, own types.FactID) {
	t.Helper()
	w = newE2EWorld(t, permissions.PermRW)
	w.bob.use(t)
	memDB, err := db.Open(projects.GetActiveDBPath(), llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	own, err = memDB.InsertFact(types.Fact{
		ID: types.NewFactID(), Content: "bob's own note in alice's space",
		Source: types.SourceUser, Timestamp: time.Now(), CallerUser: "bob",
	})
	if err != nil {
		t.Fatal(err)
	}
	memDB.Save()
	memDB.Close()
	if _, err := w.bob.publisher(t).Share([]string{string(own)}, "alice/team"); err != nil {
		t.Fatalf("share into alice/team: %v", err)
	}

	server, err := db.Open(filepath.Join(w.aliceServerRoot, "db"), llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []types.FactID{w.fact, own} {
		if _, err := server.Delete(id); err != nil {
			t.Fatal(err)
		}
	}
	server.Save()
	server.Close()
	return w, own
}

func assertStraysDropped(t *testing.T, w e2eWorld, own types.FactID) {
	t.Helper()
	if w.bob.has(t, w.fact) {
		t.Error("the reconcile kept a replica the server no longer holds")
	}
	if slices.Contains(w.bob.spaces(t, own), "alice/team") {
		t.Error("the reconcile kept bob's own fact in a space that no longer holds it")
	}
	if !w.bob.has(t, own) {
		t.Error("the reconcile deleted bob's own fact")
	}
}

// The server reports the space's membership count, so the very next
// sweep sees that bob holds more than the space does and reconciles.
func TestSweep_ReconcileDropsStraysWhenCountsDisagree(t *testing.T) {
	w, own := strayWorld(t)
	w.bob.sweep(t)
	assertStraysDropped(t, w, own)
}

// Against a server that does not report the count, the incremental
// sweep cannot see strays; the periodic full pass drops them.
func TestSweep_ReconcileFallsBackToIntervalOnOlderServers(t *testing.T) {
	w, own := strayWorld(t)
	w.hideTotals.Store(true)

	w.bob.sweep(t)
	if !w.bob.has(t, w.fact) {
		t.Fatal("setup: the incremental sweep already dropped the stray; this test proves nothing")
	}

	t.Setenv("SHMEM_RECONCILE_INTERVAL", "1ms")
	w.bob.sweep(t)
	assertStraysDropped(t, w, own)
}

// With a hosted remote, the client leaves retraction from the user's
// own projects to the server, even when its local grant mirror says the
// project is shared: exactly one unshare event lands in the space, and
// the private ledger closes the share the client recorded.
func TestDelete_HostedDefersOwnRetractionToServer(t *testing.T) {
	w := newE2EWorld(t, permissions.PermRead)

	res, err := w.alice.publisher(t).Delete([]string{string(w.fact)})
	if err != nil {
		t.Fatalf("delete: %v", err)
	}
	if !slices.Equal(res.Retracted["team"], []string{string(w.fact)}) {
		t.Errorf("Retracted = %v, want the ledgered share into team reported", res.Retracted)
	}

	if n := w.serverUnshares(t, w.fact); n != 1 {
		t.Errorf("got %d unshare events for the fact, want exactly 1 (the server's)", n)
	}

	ledger, err := shares.Open(w.alice.root)
	if err != nil {
		t.Fatal(err)
	}
	defer ledger.Close()
	active, err := ledger.ActiveShares()
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range active {
		if e.Selector == string(w.fact) {
			t.Errorf("ledger still records the deleted fact as shared: %+v", e)
		}
	}
}

// serverUnshares counts the unshare events in alice's server root that
// name the fact.
func (w e2eWorld) serverUnshares(t *testing.T, id types.FactID) int {
	t.Helper()
	server, err := db.Open(filepath.Join(w.aliceServerRoot, "db"), llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	all, err := server.Store.All()
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, f := range all {
		if f.Metadata["kind"] == "share-event" && f.Metadata["event"] == "unshare" && f.Metadata["fact_ids"] == string(id) {
			n++
		}
	}
	return n
}

// The local grant mirror no longer decides anything in hosted mode: a
// stale mirror naming a grant the server has since revoked publishes no
// retraction into a project nobody can read.
func TestDelete_HostedIgnoresStaleLocalGrantMirror(t *testing.T) {
	w := newE2EWorld(t, permissions.PermRead)
	w.setGrant(t, nil)

	if _, err := w.alice.publisher(t).Delete([]string{string(w.fact)}); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if n := w.serverUnshares(t, w.fact); n != 0 {
		t.Errorf("got %d unshare events for an ungranted project, want none", n)
	}
	if _, hasBytes := w.serverState(t); hasBytes {
		t.Error("the fact survived its owner's delete on the server")
	}
}

// A delete the server refuses fails loudly and changes nothing: the
// fact stays on this machine and on the server (so the subscriber
// keeps it consistently), the ledger still records the share, and
// nothing is reported as retracted. A retry then succeeds.
func TestDelete_HostedServerFailureDeletesNothing(t *testing.T) {
	w := newE2EWorld(t, permissions.PermRead)
	w.failDeletes.Store(true)

	res, err := w.alice.publisher(t).Delete([]string{string(w.fact)})
	if err == nil {
		t.Fatal("a delete the server refused must fail")
	}
	if len(res.Deleted) != 0 || len(res.Retracted) != 0 {
		t.Errorf("delete result = %+v, want nothing deleted or retracted", res)
	}
	if !w.alice.has(t, w.fact) {
		t.Error("the fact was deleted locally though the server never deleted it")
	}
	if _, hasBytes := w.serverState(t); !hasBytes {
		t.Error("the server lost the fact despite refusing the delete")
	}
	ledger, err := shares.Open(w.alice.root)
	if err != nil {
		t.Fatal(err)
	}
	active, err := ledger.ActiveShares()
	ledger.Close()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(active, func(e shares.Entry) bool { return e.Selector == string(w.fact) }) {
		t.Error("the ledger closed a share the server never retracted")
	}

	w.failDeletes.Store(false)
	res, err = w.alice.publisher(t).Delete([]string{string(w.fact)})
	if err != nil || !slices.Equal(res.Deleted, []string{string(w.fact)}) {
		t.Fatalf("retry: %+v, %v", res, err)
	}
	w.bob.sweep(t)
	if w.bob.has(t, w.fact) {
		t.Error("bob kept the copy after the retried delete")
	}
}

// When bob holds exactly what the space holds, a sweep reads only the
// new part of the stream: no full re-read.
func TestSweep_EqualCountsSkipFullReread(t *testing.T) {
	w := newE2EWorld(t, permissions.PermRead)
	before := w.fullListings.Load()
	w.bob.sweep(t)
	w.bob.sweep(t)
	if n := w.fullListings.Load() - before; n != 0 {
		t.Errorf("%d full re-read(s) with matching counts, want none", n)
	}
}

// A full pass that fails is retried at the reconcile cadence, not on
// every sweep; once the interval passes and the server recovers, the
// strays go.
func TestSweep_FailedReconcileBacksOff(t *testing.T) {
	w, own := strayWorld(t)
	w.failFullListings.Store(true)
	before := w.fullListings.Load()

	w.bob.sweep(t) // counts disagree: one full attempt, which fails
	w.bob.sweep(t) // backing off: no second attempt
	w.bob.sweep(t)
	if n := w.fullListings.Load() - before; n != 1 {
		t.Fatalf("%d full attempt(s) over three sweeps, want 1", n)
	}
	if !w.bob.has(t, w.fact) {
		t.Fatal("setup: a stray was dropped without a full pass")
	}

	w.failFullListings.Store(false)
	t.Setenv("SHMEM_RECONCILE_INTERVAL", "1ms")
	w.bob.sweep(t)
	assertStraysDropped(t, w, own)
}

// An agent that reads only through the local shmem-mcp (no CLI, no
// hooks) still sees an owner's delete: the read tool pulls and sweeps
// before answering. The multi-tenant server in this test runs in the
// same process with local sync enabled, and its authenticated requests
// must not sync — the subscriber's read is what drops the copy.
func TestDelete_LocalMCPReadRevokesSubscriberCopy(t *testing.T) {
	w := newE2EWorld(t, permissions.PermRead)
	if _, err := w.alice.publisher(t).Delete([]string{string(w.fact)}); err != nil {
		t.Fatalf("delete: %v", err)
	}

	w.bob.use(t)
	t.Setenv("SHMEM_QA_PROVIDER", "mock")
	defer mcpserver.EnableLocalSync()()
	ctx := context.Background()
	serverT, clientT := mcp.NewInMemoryTransports()
	if _, err := mcpserver.NewServer(llm.NewMockLLM(), "test", false).Connect(ctx, serverT, nil); err != nil {
		t.Fatal(err)
	}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "agent", Version: "test"}, nil).Connect(ctx, clientT, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()

	time.Sleep(5 * time.Millisecond) // clear the debounce (SHMEM_SWEEP_INTERVAL=1ms)
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "recall_memory", Arguments: map[string]any{"query": "burst clamp"}})
	if err != nil || res.IsError {
		t.Fatalf("recall_memory: err=%v result=%+v", err, res)
	}
	if w.bob.has(t, w.fact) {
		t.Error("bob's local MCP read kept the copy of a fact its owner deleted")
	}
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok && strings.Contains(tc.Text, "Refill instead of Burst") {
			t.Errorf("recall_memory still answered with the deleted fact: %s", tc.Text)
		}
	}
}
