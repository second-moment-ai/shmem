package mcpserver

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/permissions"
	"github.com/second-moment-ai/shmem/internal/types"
)

var testStamps = map[string]string{
	types.StampRepo:          "github.com/acme/billing",
	types.StampBranch:        "main",
	types.StampDir:           "~/src/billing",
	types.StampHost:          "laptop",
	types.StampProjectSource: "marker",
	types.StampAppProject:    "Q3 planning",
	"kind":                   "note",
}

func assertNoStamps(t *testing.T, where string, meta map[string]string) {
	t.Helper()
	for k, v := range meta {
		if types.IsStampKey(k) {
			t.Errorf("%s: %s=%q crossed to another account", where, k, v)
		}
	}
}

// Provenance stamps are the owner's: their own reads and their own
// server copy keep them, but a cross-user read (get_facts or
// list_facts_since) never returns them, and a replica pushed into
// someone else's root is stored without them.
func TestStampsStayWithTheOwner(t *testing.T) {
	isolateProjectEnv(t)
	l := newTestLLM()
	owner := RequestScope{Owner: "dan"}

	// A synced capture: the client's stamps ride add_memory's metadata.
	id := types.NewFactID()
	if _, err := AddMemoryFull(l, owner, "billing retries cap at five", "user", types.CallerIdentity{User: "dan"},
		testStamps, string(id), "", time.Time{}); err != nil {
		t.Fatal(err)
	}
	if _, err := AddMembershipSrv(l, owner, string(id), "team-memories", nil); err != nil {
		t.Fatal(err)
	}

	mine, err := GetFactsSrv(l, owner, []string{string(id)})
	if err != nil || len(mine.Facts) != 1 {
		t.Fatalf("own read: %v", err)
	}
	for k, v := range testStamps {
		if mine.Facts[0].Metadata[k] != v {
			t.Errorf("owner's copy lost %s (got %q, want %q)", k, mine.Facts[0].Metadata[k], v)
		}
	}

	reader := RequestScope{Owner: "dan", User: "taylor", CrossUser: true, Project: "team-memories"}
	got, err := GetFactsSrv(l, reader, []string{string(id)})
	if err != nil || len(got.Facts) != 1 {
		t.Fatalf("cross-user get_facts: %v", err)
	}
	assertNoStamps(t, "get_facts", got.Facts[0].Metadata)

	feed, err := ListFactsSince(l, reader, time.Unix(0, 0).Format(time.RFC3339Nano), nil, 0)
	if err != nil {
		t.Fatalf("cross-user list_facts_since: %v", err)
	}
	if len(feed.Facts) == 0 {
		t.Fatal("cross-user list_facts_since returned nothing")
	}
	for _, f := range feed.Facts {
		assertNoStamps(t, "list_facts_since", f.Metadata)
	}
	var seq int64
	arrived, err := ListFactsSince(l, reader, time.Unix(0, 0).Format(time.RFC3339Nano), &seq, 0)
	if err != nil {
		t.Fatalf("cross-user list_facts_since by arrival: %v", err)
	}
	if len(arrived.Facts) == 0 {
		t.Fatal("cross-user list_facts_since by arrival returned nothing")
	}
	for _, f := range arrived.Facts {
		assertNoStamps(t, "list_facts_since by arrival", f.Metadata)
	}
	own, err := ListFactsSince(l, owner, time.Unix(0, 0).Format(time.RFC3339Nano), nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range own.Facts {
		if f.ID == id && f.Metadata[types.StampRepo] != testStamps[types.StampRepo] {
			t.Error("owner's list_facts_since lost stamp_repo")
		}
	}

	// Taylor shares a fact of theirs into dan's space from a client that
	// still sends stamps: the replica is stored without them.
	writer := RequestScope{Owner: "dan", User: "taylor", CrossUser: true, Project: "team-memories"}
	foreign := types.NewFactID()
	if _, err := AddMembershipSrv(l, writer, string(foreign), "team-memories", &MembershipFactPayload{
		Content: "taylor's shared note", Source: "user", CallerUser: "taylor", Metadata: testStamps,
	}); err != nil {
		t.Fatalf("wire share: %v", err)
	}
	stored, err := GetFactsSrv(l, owner, []string{string(foreign)})
	if err != nil || len(stored.Facts) != 1 {
		t.Fatalf("read replica: %v", err)
	}
	assertNoStamps(t, "wire replica", stored.Facts[0].Metadata)
	if stored.Facts[0].Metadata["kind"] != "note" {
		t.Error("non-stamp metadata should survive on the replica")
	}

	// The owner's own unpushed fact arriving with its first share keeps
	// its stamps: those bytes are the owner's.
	unpushed := types.NewFactID()
	if _, err := AddMembershipSrv(l, RequestScope{User: "dan"}, string(unpushed), "team-memories", &MembershipFactPayload{
		Content: "dan's unpushed note", Source: "user", CallerUser: "dan", Metadata: testStamps,
	}); err != nil {
		t.Fatalf("own share: %v", err)
	}
	ownCopy, err := GetFactsSrv(l, RequestScope{User: "dan"}, []string{string(unpushed)})
	if err != nil || len(ownCopy.Facts) != 1 || ownCopy.Facts[0].Metadata[types.StampRepo] == "" {
		t.Errorf("owner's own payload should keep its stamps: %v %+v", err, ownCopy.Facts)
	}
}

// writeStamps records the reported app project, never overwrites what a
// client sent, and adds the server's own stamps only on stdio.
func TestWriteStamps(t *testing.T) {
	prev := stdioTransport.Load()
	t.Cleanup(func() { stdioTransport.Store(prev) })

	stdioTransport.Store(false)
	got := writeStamps(mcpClient{}, map[string]string{"kind": "note"}, " Q3 planning ", "")
	if got[types.StampAppProject] != "Q3 planning" || got["kind"] != "note" {
		t.Errorf("hosted: %v", got)
	}
	for _, k := range []string{types.StampHost, types.StampProjectSource, types.StampDir, types.StampRepo} {
		if _, ok := got[k]; ok {
			t.Errorf("hosted write stamped %s; an HTTP server knows nothing about the agent's machine", k)
		}
	}
	if got := writeStamps(mcpClient{}, nil, "", ""); got != nil {
		t.Errorf("nothing to stamp: got %v", got)
	}
	replay := writeStamps(mcpClient{}, map[string]string{types.StampAppProject: "from capture"}, "other", "")
	if replay[types.StampAppProject] != "from capture" {
		t.Errorf("client-sent stamp overwritten: %v", replay)
	}

	isolateProjectEnv(t)
	t.Setenv("CLAUDE_PROJECT_DIR", "")
	stdioTransport.Store(true)
	local := writeStamps(mcpClient{}, map[string]string{types.StampHost: "laptop"}, "", "")
	if local[types.StampHost] != "laptop" {
		t.Errorf("stdio overwrote the client's stamp_host: %v", local)
	}
	if local[types.StampProjectSource] == "" {
		t.Errorf("stdio write with no project should stamp its source: %v", local)
	}
	if _, ok := local[types.StampDir]; ok {
		t.Error("a stdio server's cwd is not the agent's; stamp_dir must be left off")
	}
	if named := writeStamps(mcpClient{}, nil, "", "billing"); named[types.StampProjectSource] != "" {
		t.Errorf("a named project has no resolution source to stamp: %v", named)
	}
}

func TestSessionDigestRecordsAppProject(t *testing.T) {
	b := sessionDigestBatch(SessionDigestInput{Facts: []string{"a", "b"}, AppProject: "Launch plan"})
	for _, f := range b {
		if f.Metadata[types.StampAppProject] != "Launch plan" || f.Metadata["capture"] != "session_digest" {
			t.Errorf("digest metadata = %v", f.Metadata)
		}
	}
	for _, f := range sessionDigestBatch(SessionDigestInput{Facts: []string{"a"}}) {
		if _, ok := f.Metadata[types.StampAppProject]; ok {
			t.Errorf("no app project reported, but stamped: %v", f.Metadata)
		}
	}
}

// A grantee can't filter on the owner's stamps: which facts matched would
// reveal the values the results strip. Their filter is fenced to keys they
// can see, so a stamp key matches nothing; the owner's filter is untouched.
func TestCrossUserStampFilterFenced(t *testing.T) {
	shmemRoot, aliceRoot, _ := setupTestUsers(t)
	mkTestProject(t, aliceRoot, "team-notes")
	_ = permissions.CreateGroup(shmemRoot, "alice", "team")
	_ = permissions.InviteToGroup(shmemRoot, "alice", "alice/team", "bob")
	_ = permissions.AcceptInvitation(shmemRoot, "bob", "alice/team")
	_ = permissions.SaveProjectPermissions(filepath.Join(aliceRoot, "projects", "team-notes"), &permissions.ProjectPermissions{
		Owner:  "alice",
		Grants: []permissions.Grant{{Group: "alice/team", Perms: permissions.PermRead}},
	})

	scope := RequestScope{Root: "/data/bob", User: "bob", Project: "alice/team-notes",
		Meta: types.MetaFilter{types.StampRepo: {"github.com/acme/secret"}, "kind": {"note"}}}
	if err := checkPermission(&scope, permissions.PermRead); err != nil {
		t.Fatalf("cross-user read: %v", err)
	}
	if vs, ok := scope.Meta[types.StampRepo]; !ok || len(vs) != 0 {
		t.Errorf("a cross-user stamp filter should be fenced to match nothing, got %v", scope.Meta)
	}
	if vs := scope.Meta["kind"]; len(vs) != 1 || vs[0] != "note" {
		t.Errorf("visible keys still filter cross-user: %v", scope.Meta)
	}
	own := RequestScope{Root: aliceRoot, User: "alice", Project: "team-notes",
		Meta: types.MetaFilter{types.StampRepo: {"github.com/acme/secret"}}}
	if err := checkPermission(&own, permissions.PermRead); err != nil {
		t.Fatalf("own read: %v", err)
	}
	if vs := own.Meta[types.StampRepo]; len(vs) != 1 {
		t.Errorf("the owner can filter on their own stamps: %v", own.Meta)
	}
}

// A grantee writing into someone else's project leaves their own stamps
// behind; the owner's root never stores another account's provenance.
func TestCrossUserWriteDropsStamps(t *testing.T) {
	isolateProjectEnv(t)
	l := newTestLLM()
	writer := RequestScope{Owner: "dan", User: "taylor", CrossUser: true, Project: "team-memories"}

	id := types.NewFactID()
	if _, err := AddMemoryFull(l, writer, "taylor's note in dan's space", "user", types.CallerIdentity{User: "taylor"},
		testStamps, string(id), "", time.Time{}); err != nil {
		t.Fatal(err)
	}
	out, err := AddMemoryBatch(l, writer, []BatchAddFact{{Content: "taylor's batched note", Metadata: testStamps}}, types.CallerIdentity{User: "taylor"})
	if err != nil || out.Stored != 1 {
		t.Fatalf("batch: %v %+v", err, out)
	}

	owner := RequestScope{Owner: "dan"}
	feed, err := ListFactsSince(l, owner, time.Unix(0, 0).Format(time.RFC3339Nano), nil, 0)
	if err != nil || len(feed.Facts) != 2 {
		t.Fatalf("owner feed: %v (%d facts)", err, len(feed.Facts))
	}
	for _, f := range feed.Facts {
		assertNoStamps(t, "cross-user write", f.Metadata)
		if f.Metadata["kind"] != "note" {
			t.Errorf("non-stamp metadata should survive: %v", f.Metadata)
		}
	}
}

// A stdio server under Claude Code stamps the session root's repo and the
// branch checked out at the time of each call, never its own cwd.
func TestWriteStampsClaudeProjectDir(t *testing.T) {
	prev := stdioTransport.Load()
	t.Cleanup(func() { stdioTransport.Store(prev) })
	isolateProjectEnv(t)
	stdioTransport.Store(true)

	repo := t.TempDir()
	write := func(name, content string) {
		t.Helper()
		p := filepath.Join(repo, ".git", name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("config", "[remote \"origin\"]\n\turl = git@github.com:acme/billing.git\n")
	write("HEAD", "ref: refs/heads/main\n")
	t.Setenv("CLAUDE_PROJECT_DIR", repo)
	t.Setenv("CLAUDE_CODE_SESSION_ID", "")
	claude := mcpClient{name: clientClaudeCode}

	got := writeStamps(claude, nil, "", "")
	if got[types.StampRepo] != "github.com/acme/billing" || got[types.StampBranch] != "main" {
		t.Fatalf("stamps = %v", got)
	}
	if _, ok := got[types.StampDir]; ok {
		t.Error("inside a repo the session root must not stand in for stamp_dir")
	}

	write("HEAD", "ref: refs/heads/topic\n")
	if got := writeStamps(claude, nil, "", ""); got[types.StampBranch] != "topic" {
		t.Errorf("branch should be read per call, got %q", got[types.StampBranch])
	}

	plain := t.TempDir()
	t.Setenv("CLAUDE_PROJECT_DIR", plain)
	got = writeStamps(claude, nil, "", "")
	if _, ok := got[types.StampRepo]; ok || got[types.StampDir] == "" {
		t.Errorf("outside a repo the root is stamp_dir: %v", got)
	}

	stdioTransport.Store(false)
	t.Setenv("CLAUDE_PROJECT_DIR", repo)
	if got := writeStamps(claude, nil, "", ""); len(got) != 0 {
		t.Errorf("an HTTP server must not stamp from its own env: %v", got)
	}
}

// The workspace root and session id come from what each known client
// provides; an unknown client gets neither, whatever the environment says.
func TestWriteStampsPerClient(t *testing.T) {
	prev := stdioTransport.Load()
	t.Cleanup(func() { stdioTransport.Store(prev) })
	isolateProjectEnv(t)
	stdioTransport.Store(true)

	repo := t.TempDir()
	for name, content := range map[string]string{
		"config": "[remote \"origin\"]\n\turl = https://github.com/acme/billing.git\n",
		"HEAD":   "ref: refs/heads/main\n",
	} {
		p := filepath.Join(repo, ".git", name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("CLAUDE_PROJECT_DIR", repo)
	t.Setenv("CLAUDE_CODE_SESSION_ID", "claude-sess")
	t.Chdir(repo)

	// Claude Code: root from CLAUDE_PROJECT_DIR, session id from env.
	got := writeStamps(mcpClient{name: clientClaudeCode}, nil, "", "")
	if got[types.StampRepo] != "github.com/acme/billing" || got["session_id"] != "claude-sess" {
		t.Errorf("claude-code: %v", got)
	}
	// A session id the call carries wins.
	if got := writeStamps(mcpClient{name: clientClaudeCode}, map[string]string{"session_id": "mine"}, "", ""); got["session_id"] != "mine" {
		t.Errorf("call's session_id overwritten: %v", got)
	}

	// Codex: root is the server's cwd, session id from the call's _meta.
	codex := mcpClient{name: clientCodex, meta: map[string]any{
		"x-codex-turn-metadata": map[string]any{"session_id": "codex-sess"},
	}}
	got = writeStamps(codex, nil, "", "")
	if got[types.StampRepo] != "github.com/acme/billing" || got[types.StampBranch] != "main" || got["session_id"] != "codex-sess" {
		t.Errorf("codex: %v", got)
	}
	if got := writeStamps(mcpClient{name: clientCodex, meta: map[string]any{"sessionId": "top-level"}}, nil, "", ""); got["session_id"] != "top-level" {
		t.Errorf("codex top-level sessionId: %v", got)
	}

	// Gemini CLI: root is the server's cwd; it gives no session id.
	got = writeStamps(mcpClient{name: clientGemini}, nil, "", "")
	if got[types.StampRepo] != "github.com/acme/billing" {
		t.Errorf("gemini: %v", got)
	}
	if _, ok := got["session_id"]; ok {
		t.Errorf("gemini gives no session id, and Claude's env must not stand in: %v", got)
	}

	// Unknown client: no root, no session id, even with Claude's variables
	// in the environment and a repo as cwd.
	got = writeStamps(mcpClient{name: "some-editor"}, nil, "", "")
	for _, k := range []string{types.StampRepo, types.StampBranch, types.StampDir, "session_id"} {
		if _, ok := got[k]; ok {
			t.Errorf("unknown client stamped %s: %v", k, got)
		}
	}
}
