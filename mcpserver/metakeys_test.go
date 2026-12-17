package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/permissions"
	"github.com/second-moment-ai/shmem/internal/readfact"
	"github.com/second-moment-ai/shmem/internal/remotedb"
	"github.com/second-moment-ai/shmem/internal/sharing"
	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/sync"
	"github.com/second-moment-ai/shmem/internal/types"
)

// The registry names the keys that other packages define and act on, in
// the class their code relies on.
func TestMetaRegistryNamesShmemKeys(t *testing.T) {
	for k, want := range map[string]types.MetaClass{
		store.ViaKey: types.MetaStamped, store.ReplicaClaimKey: types.MetaStamped, store.AuthorStampKey: types.MetaStamped,
		readfact.Key: types.MetaReservedValue, readfact.KeyTool: types.MetaReservedKey,
		readfact.KeyQuery: types.MetaReservedKey, readfact.KeyReturned: types.MetaReservedKey,
		sharing.MetaEditedFrom: types.MetaReservedKey, sharing.MetaNarratedFrom: types.MetaReservedKey,
		sync.UnsyncedProjectKey: types.MetaFree,
	} {
		if e, _ := types.LookupMetaKey(k); e.Class != want {
			t.Errorf("%s: class %d, want %d", k, e.Class, want)
		}
	}
	if !types.ReservedMetaValue(readfact.Key, readfact.Kind) || store.TravelsEntry(readfact.Key, readfact.Kind) {
		t.Error("the read label is a reserved value of kind that stays home")
	}
	if !store.TravelsEntry(store.AuthorStampKey, "a@b") || !store.TravelsEntry(store.ReplicaClaimKey, "1") ||
		store.VisibleEntry(store.AuthorStampKey, "a@b") {
		t.Error("the placement keys travel to the receiving server and are not shown there")
	}
}

// refusedMeta are metadata a caller may not write, each with what the
// error must name.
var refusedMeta = []struct {
	meta map[string]any
	name string
}{
	{map[string]any{"capture": "hook"}, `key "capture"`},
	{map[string]any{"session_id": "s1", "branch": "dev"}, `key "session_id"`},
	{map[string]any{"distilled_from": "a,b"}, `key "distilled_from"`},
	{map[string]any{"read_tool": "ask_memory"}, `key "read_tool"`},
	{map[string]any{"kind": "read"}, `kind="read"`},
	{map[string]any{"kind": "share-event", "event": "share"}, `kind="share-event"`},
	// The store takes the label's earlier spelling as the label
	// (readfact.LabelCapture), so a caller may not plant a read with it.
	{map[string]any{"shmem_kind": "read"}, `shmem_kind="read"`},
}

// acceptedMeta are free keys (a free value of kind, a skill's
// shmem_version, a capture integration's client, provenance stamps) beside
// stamped keys that shmem drops without an error.
func acceptedMeta(kind string) map[string]any {
	return map[string]any{
		"kind": kind, "shmem_version": "0.3.52", "client": "cowork",
		"via": "wire", "replica": "1", "import_key": "i", "dedup_key": "k",
		"stamp_repo": "github.com/acme/x", "stamp_host": "box", "caller_user": "mallory",
	}
}

// checkAccepted reports a stored fact whose metadata doesn't show the
// registry applied to acceptedMeta(kind).
func checkAccepted(t *testing.T, where string, f types.Fact, kind string) {
	t.Helper()
	m := f.Metadata
	if m["kind"] != kind || m["shmem_version"] != "0.3.52" || m["client"] != "cowork" {
		t.Errorf("%s: free keys lost: %v", where, m)
	}
	// A write's own provenance stamps win over the server's (stamps.Merge).
	if m["stamp_repo"] != "github.com/acme/x" || m["stamp_host"] != "box" {
		t.Errorf("%s: the write's provenance stamps were lost: %v", where, m)
	}
	for _, k := range []string{"via", "replica", "import_key", "dedup_key"} {
		if _, ok := m[k]; ok {
			t.Errorf("%s: stamped key %s kept: %v", where, k, m)
		}
	}
	if m["caller_user"] == "mallory" || f.CallerUser == "mallory" {
		t.Errorf("%s: a caller's identity was kept: %v", where, m)
	}
}

// factsByContent maps each fact in the local store to its content.
func factsByContent(t *testing.T) map[string]types.Fact {
	t.Helper()
	got := map[string]types.Fact{}
	for _, f := range localFacts(t) {
		got[f.Content] = f
	}
	return got
}

// Every caller-facing MCP write applies the metadata key registry: a
// reserved key or a reserved value of kind refuses the write with an
// error naming it, a dedup_key or not, and stores nothing; stamped keys
// are dropped without an error; free keys, kind=feedback and
// kind=bug-report among them, are kept.
func TestCallerWritesApplyMetaRegistry(t *testing.T) {
	localInstall(t)
	type write func(cs *mcp.ClientSession, content string, dedupKey string, meta map[string]any) (*mcp.CallToolResult, error)
	addMemory := func(cs *mcp.ClientSession, content, dedupKey string, meta map[string]any) (*mcp.CallToolResult, error) {
		args := map[string]any{"content": content, "metadata": meta}
		if dedupKey != "" {
			args["dedup_key"] = dedupKey
		}
		return cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "add_memory", Arguments: args})
	}
	addBatch := func(cs *mcp.ClientSession, content, dedupKey string, meta map[string]any) (*mcp.CallToolResult, error) {
		entry := map[string]any{"content": content, "metadata": meta}
		if dedupKey != "" {
			entry["dedup_key"] = dedupKey
		}
		return cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "add_memory_batch", Arguments: map[string]any{
			"facts": []map[string]any{{"content": "an ordinary entry before " + content}, entry},
		}})
	}
	addMembership := func(cs *mcp.ClientSession, content, _ string, meta map[string]any) (*mcp.CallToolResult, error) {
		return cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "add_membership", Arguments: map[string]any{
			"fact_id": string(types.NewFactID()), "project": "team",
			"fact": map[string]any{"content": content, "source": "tool", "metadata": meta},
		}})
	}
	n := 0
	for _, c := range []struct {
		name   string
		hosted bool
		w      write
	}{
		{"stdio add_memory", false, addMemory},
		{"hosted add_memory", true, addMemory},
		{"stdio add_memory_batch", false, addBatch},
		{"hosted add_memory_batch", true, addBatch},
		{"stdio add_membership", false, addMembership},
	} {
		// A session sets the server's transport, so each case makes
		// its own before it writes.
		cs := sessionAs(t, "agent", c.hosted)
		var refused []string
		for _, r := range refusedMeta {
			for _, key := range []string{"", "k-refused"} {
				n++
				content := fmt.Sprintf("%s refused write %d", c.name, n)
				res, err := c.w(cs, content, key, r.meta)
				msg := toolError(res, err)
				if err == nil && !res.IsError || !strings.Contains(msg, "reserved for shmem") || !strings.Contains(msg, r.name) {
					t.Errorf("%s with %v (dedup_key %q): %q, want an error naming %s", c.name, r.meta, key, msg, r.name)
				}
				refused = append(refused, content, "an ordinary entry before "+content)
			}
		}
		for _, kind := range []string{"feedback", "bug-report"} {
			content := c.name + " accepted " + kind
			if res, err := c.w(cs, content, "", acceptedMeta(kind)); err != nil || res.IsError {
				t.Fatalf("%s with %v: %v", c.name, acceptedMeta(kind), toolError(res, err))
			}
		}
		got := factsByContent(t)
		for _, content := range refused {
			if _, ok := got[content]; ok {
				t.Errorf("%s: %q from a refused write was stored", c.name, content)
			}
		}
		for _, kind := range []string{"feedback", "bug-report"} {
			content := c.name + " accepted " + kind
			f, ok := got[content]
			if !ok {
				t.Errorf("%s: %q was not stored", c.name, content)
				continue
			}
			checkAccepted(t, content, f, kind)
		}
	}
}

// On a local stdio server, add_membership's payload can't name another
// author or owner, just as add_memory's metadata can't: the fact is
// written as this process's user, under the client's agent label, and
// owned by that user.
func TestStdioAddMembershipStampsIdentity(t *testing.T) {
	localInstall(t)
	t.Setenv("SHMEM_CALLER_USER", testStamp)
	t.Setenv("SHMEM_CALLER_AGENT", "")
	cs := sessionAs(t, "agent", false)
	id := types.NewFactID()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "add_membership", Arguments: map[string]any{
		"fact_id": string(id), "project": "team",
		"fact": map[string]any{"content": "a fact in a teammate's voice", "source": "tool",
			"caller_user": "teammate", "owner_user": "teammate", "caller_agent": "human"},
	}})
	if err != nil || res.IsError {
		t.Fatalf("add_membership: %v", toolError(res, err))
	}
	f, ok := localFacts(t)[id]
	if !ok {
		t.Fatalf("fact %s was not stored", id)
	}
	if f.CallerUser != testStamp || f.OwnerUser != testStamp || f.CallerAgent != "agent" {
		t.Errorf("stored as caller %q, owner %q, agent %q; want %q, %q, %q",
			f.CallerUser, f.OwnerUser, f.CallerAgent, testStamp, testStamp, "agent")
	}
}

// The HTTP API's POST /v1/memories is add_memory: the registry applies,
// with or without a dedup_key, and a refusal is an invalid request whose
// message names the key.
func TestHTTPAddAppliesMetaRegistry(t *testing.T) {
	w := newFactAPIWorld(t)
	alice := map[string]string{"Authorization": "Bearer alice-token", "Content-Type": "application/json"}
	for _, r := range refusedMeta {
		for _, key := range []string{"", `"dedup_key":"k1",`} {
			body := fmt.Sprintf(`{"content":"a refused write",%s"metadata":%s}`, key, jsonOf(t, r.meta))
			code, out := apiCall(t, "POST", w.srv+"/v1/memories", alice, body)
			if code != 400 || errCode(out) != "invalid" || !strings.Contains(fmt.Sprint(out), r.name) {
				t.Errorf("add %s: %d %v, want invalid naming %s", body, code, out, r.name)
			}
		}
	}
	for _, kind := range []string{"feedback", "bug-report"} {
		body := fmt.Sprintf(`{"content":"an accepted %s","metadata":%s}`, kind, jsonOf(t, acceptedMeta(kind)))
		if code, out := apiCall(t, "POST", w.srv+"/v1/memories", alice, body); code != 200 {
			t.Fatalf("add %s: %d %v", body, code, out)
		}
	}
	// Read alice's facts back through the server, which holds her store:
	// opening it a second time from disk races the server's own writers
	// against the test's temp-dir cleanup.
	var out ListFactsSinceOutput
	since := map[string]any{"since": time.Unix(0, 0).UTC().Format(time.RFC3339Nano)}
	if _, err := w.alice.CallToolStructured(context.Background(), "list_facts_since", since, &out); err != nil {
		t.Fatal(err)
	}
	seen := 0
	for _, f := range out.Facts {
		switch {
		case f.Content == "a refused write":
			t.Errorf("a refused write was stored: %v", f.Metadata)
		case strings.HasPrefix(f.Content, "an accepted "):
			seen++
			checkAccepted(t, f.Content, f, strings.TrimPrefix(f.Content, "an accepted "))
		}
	}
	if seen != 2 {
		t.Errorf("stored %d accepted writes, want 2", seen)
	}
}

// Replication keeps a fact's metadata as stored, reserved keys and values
// and stamps included: sync's replicate tools, an older client's sync
// push through add_memory and add_memory_batch (legacySyncPush), and a
// sharing client's add_membership payload to a hosted server. Only who
// wrote the fact and how it arrived are the server's own.
func TestReplicationKeepsReservedMetadata(t *testing.T) {
	localInstall(t)
	stored := map[string]string{
		"capture": "hook", "session_id": "s1", "distilled_from": "a,b", "parent_fact_id": "p",
		"kind": "read", "read_tool": "ask_memory", "stamp_repo": "github.com/acme/x", "import_key": "i",
		"replica": "1", "author_stamp": "alice@laptop",
	}
	// Every provenance stamp, so a sync hop that dropped any one of them
	// fails here.
	for k, v := range testStamps {
		if types.IsStampKey(k) {
			stored[k] = v
		}
	}
	meta := func() map[string]any {
		m := map[string]any{"caller_user": "mallory", "caller_agent": "x", "via": "wire"}
		for k, v := range stored {
			m[k] = v
		}
		return m
	}
	agent := hostedSessionAs(t, "agent")
	legacy := hostedSessionAs(t, remotedb.DefaultClientName)
	var contents []string
	for _, c := range []struct {
		cs     *mcp.ClientSession
		client string
		tool   string
		args   func(content string) map[string]any
	}{
		{agent, "agent", "replicate_memory", func(content string) map[string]any {
			return map[string]any{"content": content, "dedup_key": "k1", "metadata": meta()}
		}},
		{agent, "agent", "replicate_memory_batch", func(content string) map[string]any {
			return map[string]any{"facts": []map[string]any{{"content": content, "dedup_key": "k2", "metadata": meta()}}}
		}},
		{legacy, remotedb.DefaultClientName, "add_memory", func(content string) map[string]any {
			return map[string]any{"content": content, "dedup_key": "k3", "metadata": meta()}
		}},
		{legacy, remotedb.DefaultClientName, "add_memory_batch", func(content string) map[string]any {
			return map[string]any{"facts": []map[string]any{{"content": content, "dedup_key": "k4", "metadata": meta()}}}
		}},
		{agent, "agent", "add_membership", func(content string) map[string]any {
			return map[string]any{"fact_id": string(types.NewFactID()), "project": "team",
				"fact": map[string]any{"content": content, "source": "tool", "metadata": meta()}}
		}},
	} {
		content := "replicated through " + c.tool + " by " + c.client
		contents = append(contents, content)
		res, err := c.cs.CallTool(context.Background(), &mcp.CallToolParams{Name: c.tool, Arguments: c.args(content)})
		if err != nil || res.IsError {
			t.Fatalf("%s: %v", c.tool, toolError(res, err))
		}
	}
	got := factsByContent(t)
	for _, content := range contents {
		f, ok := got[content]
		if !ok {
			t.Errorf("%q was not stored", content)
			continue
		}
		// Who wrote the fact and how it arrived are the server's own on
		// every write, add_membership's payload included
		// (types.ServerOnlyMetaKey).
		if f.Metadata["caller_user"] == "mallory" || f.Metadata["caller_agent"] == "x" || f.Metadata["via"] == "wire" {
			t.Errorf("%q: the server's own keys were taken from the write: %v", content, f.Metadata)
		}
		for k, v := range stored {
			// add_membership places the fact itself and drops a
			// replica claim, as it always has (AddMembershipSrv).
			if k == store.ReplicaClaimKey && strings.Contains(content, "add_membership") {
				continue
			}
			if f.Metadata[k] != v {
				t.Errorf("%q: %s = %q, want %q kept (%v)", content, k, f.Metadata[k], v, f.Metadata)
			}
		}
	}
}

// jsonOf is v as JSON.
func jsonOf(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// kind travels into another account's root with any value but read: a
// share event and a feedback note keep it, a read's label is dropped.
// Single and batch writes alike, at the functions the tools call; a
// membership payload labelled a read is refused outright, as a read is
// never placed in another account's project.
func TestCrossUserKindTravelsExceptRead(t *testing.T) {
	isolateProjectEnv(t)
	l := newTestLLM()
	writer := RequestScope{Owner: "sam", User: "taylor", CrossUser: true, Project: "team"}
	who := types.CallerIdentity{User: "taylor"}
	ids := map[types.FactID]string{}
	for _, kind := range []string{"feedback", "share-event", "read"} {
		single, batched, member := types.NewFactID(), types.NewFactID(), types.NewFactID()
		ids[single], ids[batched] = kind, kind
		if _, err := AddMemoryFull(l, writer, "taylor's single "+kind, "user", who,
			map[string]string{"kind": kind}, string(single), "", time.Time{}); err != nil {
			t.Fatal(err)
		}
		if out, err := AddMemoryBatch(l, writer, []BatchAddFact{{ID: string(batched), Content: "taylor's batched " + kind,
			Source: "user", Metadata: map[string]string{"kind": kind}}}, who); err != nil || out.Stored != 1 {
			t.Fatalf("batch: %+v %v", out, err)
		}
		_, err := AddMembershipSrv(l, writer, string(member), "team", &MembershipFactPayload{
			Content: "taylor's shared " + kind, Source: "tool", CallerUser: "taylor",
			Metadata: map[string]string{"kind": kind},
		})
		if kind == "read" {
			if !errors.Is(err, permissions.ErrPermissionDenied) {
				t.Errorf("membership payload labelled a read: %v, want refused", err)
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		ids[member] = kind
	}
	var want []string
	for id := range ids {
		want = append(want, string(id))
	}
	got, err := GetFactsSrv(l, RequestScope{Owner: "sam"}, want)
	if err != nil || len(got.Facts) != len(want) {
		t.Fatalf("get: %v, %d facts, want %d", err, len(got.Facts), len(want))
	}
	for _, f := range got.Facts {
		kind := ids[f.ID]
		wantKind := kind
		if kind == "read" {
			wantKind = ""
		}
		if f.Metadata["kind"] != wantKind {
			t.Errorf("%q landed in sam's root with kind %q, want %q", f.Content, f.Metadata["kind"], wantKind)
		}
	}
}

// A reader in another account sees kind, but never kind=read, and a
// filter of theirs on kind=read matches nothing.
func TestAudienceHidesReadKind(t *testing.T) {
	for _, c := range []struct {
		meta map[string]string
		want string
	}{
		{map[string]string{"kind": "feedback", "session_id": "s"}, "feedback"},
		{map[string]string{"kind": "share-event", "event": "share"}, "share-event"},
		{map[string]string{"kind": "read"}, ""},
	} {
		if got := store.AudienceMetadata(c.meta)["kind"]; got != c.want {
			t.Errorf("audience of %v: kind = %q, want %q", c.meta, got, c.want)
		}
	}
	fenced := fenceMetaFilter(types.MetaFilter{"kind": {"read", "feedback"}})
	if len(fenced["kind"]) != 1 || fenced["kind"][0] != "feedback" {
		t.Errorf("fenced filter = %v, want kind=feedback only", fenced)
	}
	if fenceMetaFilter(types.MetaFilter{"kind": {"read"}}).Matches(map[string]string{"kind": "read"}) {
		t.Error("a reader's filter on kind=read should match nothing")
	}
}
