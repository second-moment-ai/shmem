package mcpserver

import (
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/ops"
	"github.com/second-moment-ai/shmem/internal/permissions"
	"github.com/second-moment-ai/shmem/internal/readfact"
	"github.com/second-moment-ai/shmem/internal/sharing"
	"github.com/second-moment-ai/shmem/internal/types"
)

// sharedProjectWithRead puts a work fact and a read (kind=read) about the
// same thing in the owner's team-memories project, as a capture in a
// shared project's directory would, and returns their ids.
func sharedProjectWithRead(t *testing.T) (work, read types.FactID) {
	t.Helper()
	l := newTestLLM()
	owner := RequestScope{Owner: "dan"}
	work = addTestFact(t, owner, "the burst clamp used Refill instead of Burst", "dan")
	read = types.NewFactID()
	if _, err := AddMemoryFull(l, owner, "[mcp__shmem__ask_memory] {\"question\":\"burst clamp?\"}\nThe burst clamp was fixed by taylor",
		"tool", types.CallerIdentity{User: "dan"}, readfact.Label(nil), string(read), "", time.Time{}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []types.FactID{work, read} {
		if _, err := AddMembershipSrv(l, owner, string(id), "team-memories", nil); err != nil {
			t.Fatal(err)
		}
	}
	return work, read
}

func factIDsOf(facts []types.Fact) []types.FactID {
	out := make([]types.FactID, len(facts))
	for i, f := range facts {
		out[i] = f.ID
	}
	return out
}

func containsID(ids []types.FactID, id types.FactID) bool {
	for _, x := range ids {
		if x == id {
			return true
		}
	}
	return false
}

// A teammate reading a shared project never sees the owner's reads, by
// any read path: get_facts, the fact and membership feeds a space sweep
// pulls, the project's size, and recall. The owner's own reads (own-root
// sync included) still get them.
func TestCrossUserReadsLeaveOutReadFacts(t *testing.T) {
	isolateProjectEnv(t)
	l := newTestLLM()
	work, read := sharedProjectWithRead(t)
	owner := RequestScope{Owner: "dan"}
	reader := RequestScope{Owner: "dan", User: "taylor", CrossUser: true, Project: "team-memories"}

	got, err := GetFactsSrv(l, reader, []string{string(work)})
	if err != nil {
		t.Fatal(err)
	}
	if ids := factIDsOf(got.Facts); len(ids) != 1 || ids[0] != work {
		t.Errorf("get_facts across users = %v, want only %s", ids, work)
	}
	// A read is refused as a fact outside the project is.
	_, err = GetFactsSrv(l, reader, []string{string(work), string(read)})
	if !errors.Is(err, permissions.ErrPermissionDenied) || !strings.Contains(err.Error(), "is not in project") {
		t.Errorf("get_facts of a read across users = %v, want the not-in-project refusal", err)
	}

	epoch := time.Time{}.Format(time.RFC3339Nano)
	feed, err := ListFactsSince(l, reader, epoch, nil, 100)
	if err != nil {
		t.Fatal(err)
	}
	if ids := factIDsOf(feed.Facts); containsID(ids, read) || !containsID(ids, work) {
		t.Errorf("list_facts_since across users = %v, want %s without %s", ids, work, read)
	}
	var zero int64
	feed, err = ListFactsSince(l, reader, epoch, &zero, 100)
	if err != nil {
		t.Fatal(err)
	}
	if ids := factIDsOf(feed.Facts); containsID(ids, read) || !containsID(ids, work) {
		t.Errorf("list_facts_since by arrival across users = %v, want %s without %s", ids, work, read)
	}

	ms, err := ListMembershipsSinceSrv(l, reader, epoch, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(ms.Memberships) != 1 || ms.Memberships[0].FactID != work {
		t.Errorf("list_memberships_since across users = %+v, want only %s", ms.Memberships, work)
	}
	if ms.ProjectTotal == nil || *ms.ProjectTotal != 1 {
		t.Errorf("project_total across users = %v, want 1", ms.ProjectTotal)
	}

	out, err := RecallMemory(l, reader, "burst clamp", 10, 0, 0, "", "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "fixed by taylor") || !strings.Contains(out, "Refill") {
		t.Errorf("recall across users = %q, want the work fact without the owner's read", out)
	}

	// The owner's own root, as own-account sync reads it, keeps them.
	mine, err := ListFactsSince(l, owner, epoch, nil, 100)
	if err != nil {
		t.Fatal(err)
	}
	if !containsID(factIDsOf(mine.Facts), read) {
		t.Error("own-root list_facts_since must include reads: own-account sync carries them")
	}
	ownMs, err := ListMembershipsSinceSrv(l, owner, epoch, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(ownMs.Memberships) != 2 {
		t.Errorf("own-root memberships = %+v, want both", ownMs.Memberships)
	}
	own, err := GetFactsSrv(l, owner, []string{string(read)})
	if err != nil || len(own.Facts) != 1 {
		t.Errorf("owner's get_facts of a read = %v, %v", own.Facts, err)
	}
}

// A teammate's client can't place a read in another account's project
// over the wire, whatever it sends.
func TestAddMembershipCrossUserRefusesReads(t *testing.T) {
	isolateProjectEnv(t)
	l := newTestLLM()
	writer := RequestScope{Owner: "dan", User: "taylor", CrossUser: true, Project: "team-memories"}
	_, err := AddMembershipSrv(l, writer, string(types.NewFactID()), "team-memories", &MembershipFactPayload{
		Content: "[mcp__shmem__recall_memory] {\"query\":\"x\"}\n[1] y", Source: "tool", CallerUser: "taylor",
		Metadata: readfact.Label(nil),
	})
	if !errors.Is(err, permissions.ErrPermissionDenied) || !strings.Contains(err.Error(), "read") {
		t.Fatalf("cross-user placement of a read = %v, want refused", err)
	}
}

// share_facts of a read is the caller's mistake, not a server fault.
func TestShareOfReadIsInvalid(t *testing.T) {
	err := classifySharing(sharing.RefuseReads([]types.Fact{{ID: "r", Metadata: readfact.Label(nil)}}))
	if ops.CodeOf(err) != ops.Invalid {
		t.Errorf("code = %v, want invalid", ops.CodeOf(err))
	}
}

// A page of the memberships feed that would hold only reads is never
// returned empty with has_more: clients stop at an empty page and move
// their cursor only from rows they are given, so such a page would stall
// a teammate's sync for good. Unlabelled reads (stored before capture
// labelled them) are left out like labelled ones.
func TestCrossUserMembershipFeedSkipsPastReads(t *testing.T) {
	isolateProjectEnv(t)
	l := newTestLLM()
	owner := RequestScope{Owner: "dan"}
	reader := RequestScope{Owner: "dan", User: "taylor", CrossUser: true, Project: "team-memories"}
	add := func(content string, meta map[string]string) types.FactID {
		id := types.NewFactID()
		if _, err := AddMemoryFull(l, owner, content, "tool", types.CallerIdentity{User: "dan"}, meta,
			string(id), "", time.Time{}); err != nil {
			t.Fatal(err)
		}
		if _, err := AddMembershipSrv(l, owner, string(id), "team-memories", nil); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Millisecond) // distinct membership timestamps
		return id
	}
	for i := 0; i < 3; i++ {
		add("[mcp__shmem__ask_memory] {\"question\":\"q\"}\nanswer", readfact.Label(nil))
		add("[Bash] shmem query clamp\nresults", nil)
	}
	work := add("the burst clamp used Refill instead of Burst", nil)

	since := time.Time{}.Format(time.RFC3339Nano)
	var got []types.FactID
	for pass := 0; pass < 10; pass++ {
		page, err := ListMembershipsSinceSrv(l, reader, since, 2)
		if err != nil {
			t.Fatal(err)
		}
		if page.HasMore && len(page.Memberships) == 0 {
			t.Fatal("an empty page with has_more: a client would stall here")
		}
		for _, m := range page.Memberships {
			got = append(got, m.FactID)
		}
		if !page.HasMore || len(page.Memberships) == 0 {
			break
		}
		since = page.Memberships[len(page.Memberships)-1].TS.Format(time.RFC3339Nano)
	}
	if len(got) != 1 || got[0] != work {
		t.Errorf("memberships across users = %v, want only %s", got, work)
	}

	// The facts feed, by time and by arrival, moves past reads the same way.
	for _, byArrival := range []bool{false, true} {
		var seq *int64
		if byArrival {
			zero := int64(0)
			seq = &zero
		}
		since := time.Time{}.Format(time.RFC3339Nano)
		var facts []types.FactID
		for pass := 0; pass < 10; pass++ {
			page, err := ListFactsSince(l, reader, since, seq, 2)
			if err != nil {
				t.Fatal(err)
			}
			if page.HasMore && len(page.Facts) == 0 {
				t.Fatalf("facts feed (by arrival %v): an empty page with has_more", byArrival)
			}
			facts = append(facts, factIDsOf(page.Facts)...)
			if !page.HasMore {
				break
			}
			if byArrival {
				seq = page.NextSeq
			} else {
				since = page.NextSince
			}
		}
		if len(facts) != 1 || facts[0] != work {
			t.Errorf("facts feed across users (by arrival %v) = %v, want only %s", byArrival, facts, work)
		}
	}
}

// add_membership's read refusal is seen only by the fact's owner holding
// its content: anyone else gets the refusal every existing fact gets, so
// it reveals nothing about a fact they can't read.
func TestAddMembershipReadRefusalAfterPossession(t *testing.T) {
	isolateProjectEnv(t)
	l := newTestLLM()
	_, read := sharedProjectWithRead(t)
	writer := RequestScope{Owner: "dan", User: "taylor", CrossUser: true, Project: "team-memories"}
	_, err := AddMembershipSrv(l, writer, string(read), "team-memories", nil)
	if err == nil || strings.Contains(err.Error(), "is a read") {
		t.Fatalf("bare-id attach of another's read = %v, want the possession refusal", err)
	}
}

// A read a development build labelled under the label's earlier key
// (shmem_kind=read), in a project shared with a teammate, is relabelled
// kind=read at the store's next open and stays out of every read the
// teammate makes; a share of it is refused. Its content is a typed
// `shmem ask`, which content alone would not mark as a read.
func TestDevBuildReadStaysUnshared(t *testing.T) {
	isolateProjectEnv(t)
	l := newTestLLM()
	owner := RequestScope{Owner: "dan"}
	reader := RequestScope{Owner: "dan", User: "taylor", CrossUser: true, Project: "team-memories"}
	work := addTestFact(t, owner, "the burst clamp used Refill instead of Burst", "dan")
	read := types.NewFactID()
	if _, err := AddMemoryFull(l, owner, "shmem ask why was the burst clamp fixed by taylor", "user",
		types.CallerIdentity{User: "dan"}, readfact.Label(nil), string(read), "", time.Time{}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []types.FactID{work, read} {
		if _, err := AddMembershipSrv(l, owner, string(id), "team-memories", nil); err != nil {
			t.Fatal(err)
		}
	}
	// What a development build left: the label under the earlier key, the
	// keys beside it under that build's names, its backfill done under the
	// earlier resume table, and no backfill of this build's yet.
	path, err := GetDBPathScoped(owner)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite", filepath.Join(path, "facts", "shmem.db"))
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`UPDATE facts SET metadata = json_set(json_remove(metadata, '$.kind'), '$.shmem_kind', 'read',
				'$.shmem_read_tool', 'shmem ask', '$.shmem_read_query', 'why was the burst clamp fixed')
			WHERE json_extract(metadata, '$.kind') = 'read'`,
		`DROP TABLE read_kind_backfill`,
		`CREATE TABLE read_label_backfill (done_rid INTEGER NOT NULL)`,
	} {
		if _, err := raw.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	raw.Close()

	got, err := GetFactsSrv(l, owner, []string{string(read)})
	if err != nil || len(got.Facts) != 1 || !readfact.IsRead(got.Facts[0].Metadata) || got.Facts[0].Metadata["shmem_kind"] != "" {
		t.Fatalf("owner's read after the open = %+v, %v; want it labelled kind=read", got.Facts, err)
	}
	if m := got.Facts[0].Metadata; m[readfact.KeyTool] != "shmem ask" || m[readfact.KeyQuery] != "why was the burst clamp fixed" ||
		m["shmem_read_tool"] != "" || m["shmem_read_query"] != "" {
		t.Errorf("owner's read after the open: metadata %v, want the read keys under their current names", m)
	}
	if err := sharing.RefuseReads(got.Facts); !errors.Is(err, sharing.ErrReadNotShareable) {
		t.Errorf("share of the relabelled read = %v, want refused", err)
	}
	if _, err := GetFactsSrv(l, reader, []string{string(read)}); !errors.Is(err, permissions.ErrPermissionDenied) {
		t.Errorf("teammate's get_facts of the read = %v, want refused", err)
	}
	ms, err := ListMembershipsSinceSrv(l, reader, time.Time{}.Format(time.RFC3339Nano), 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(ms.Memberships) != 1 || ms.Memberships[0].FactID != work || ms.ProjectTotal == nil || *ms.ProjectTotal != 1 {
		t.Errorf("teammate's memberships = %+v (total %v), want only %s", ms.Memberships, ms.ProjectTotal, work)
	}
	for _, scope := range []RequestScope{owner, reader} {
		out, err := RecallMemory(l, scope, "burst clamp", 10, 0, 0, "", "", "", "")
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(out, "fixed by taylor") || !strings.Contains(out, "Refill") {
			t.Errorf("recall as %s = %q, want the work fact without the read", scope.User, out)
		}
	}
}
