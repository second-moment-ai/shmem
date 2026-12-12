package mcpserver

import (
	"fmt"
	"github.com/second-moment-ai/shmem/internal/ops"
	"net/http"
	"testing"
	"time"
)

// The sharing operations over the HTTP API, one route each: what a
// client gets back, the status each failure maps to, and the cross-site
// check on a browser session's writes.
func TestHTTPSharingOperations(t *testing.T) {
	w := newFactAPIWorld(t)
	t.Setenv("SHMEM_SCAN_PROVIDER", "mock") // scans never reach a real model
	SetAPIAuth(fakeSession{users: w.users})
	t.Cleanup(func() { SetAPIAuth(nil) })
	alice := map[string]string{"Authorization": "Bearer alice-token"}
	bob := map[string]string{"Authorization": "Bearer bob-token"}
	carol := map[string]string{"Authorization": "Bearer carol-token"}
	want := func(name string, wantCode int, gotCode int, out map[string]any) {
		t.Helper()
		if gotCode != wantCode {
			t.Errorf("%s: %d %v, want %d", name, gotCode, out, wantCode)
		}
	}

	// sharing.get / sharing.set
	code, out := apiCall(t, "GET", w.srv+"/v1/sharing", alice, "")
	want("sharing.get", 200, code, out)
	if out["spaces"] == nil || out["sharing_off"] != nil {
		t.Errorf("sharing.get for alice, sharing on: %v", out)
	}
	if code, out := apiCall(t, "GET", w.srv+"/v1/sharing", carol, ""); code != 200 || out["sharing_off"] != true {
		t.Errorf("sharing.get for carol, sharing off: %d %v", code, out)
	}
	code, out = apiCall(t, "PUT", w.srv+"/v1/sharing", map[string]string{"Cookie": "session=carol"}, `{"enabled":true}`)
	want("sharing.set by session without the request header", 403, code, out)
	code, out = apiCall(t, "PUT", w.srv+"/v1/sharing", map[string]string{"Cookie": "session=carol", RequestHeader: "1"}, `{"enabled":true}`)
	if code != 200 || out["enabled"] != true || out["changed"] != true {
		t.Errorf("sharing.set by session: %d %v", code, out)
	}

	// share_rules.get / share_rules.set
	code, out = apiCall(t, "GET", w.srv+"/v1/share-rules", alice, "")
	if code != 200 || out["content"] == nil {
		t.Errorf("share_rules.get: %d %v", code, out)
	}
	code, out = apiCall(t, "PUT", w.srv+"/v1/share-rules", alice, `{"content":"rules: []\n","version":"stale"}`)
	if code != 409 || errCode(out) != "conflict" {
		t.Errorf("share_rules.set on a stale version: %d %v", code, out)
	}

	// scans.create / scans.get
	code, out = apiCall(t, "POST", w.srv+"/v1/scans", alice, `{"auto_share":true}`)
	want("scans.create with auto_share and no since", 400, code, out)
	code, out = apiCall(t, "POST", w.srv+"/v1/scans", alice, `{"since":"yesterday-ish"}`)
	want("scans.create with a bad since", 400, code, out)
	future := time.Now().Add(48 * time.Hour).UTC().Format("2006-01-02")
	code, out = apiCall(t, "POST", w.srv+"/v1/scans", alice, `{"since":"`+future+`"}`)
	want("scans.create replaying from the future", 400, code, out)
	code, out = apiCall(t, "POST", w.srv+"/v1/scans", bob, `{}`)
	if code != 403 || errCode(out) != "forbidden" {
		t.Errorf("scans.create with sharing off: %d %v", code, out)
	}
	code, out = apiCall(t, "POST", w.srv+"/v1/scans", alice, `{}`)
	id, _ := out["id"].(string)
	if code != 200 || out["kind"] != "recent" || id == "" {
		t.Fatalf("scans.create: %d %v", code, out)
	}
	if code, out := apiCall(t, "GET", w.srv+"/v1/scans/"+id, alice, ""); code != 200 || out["id"] != id {
		t.Errorf("scans.get: %d %v", code, out)
	}
	if code, out := apiCall(t, "GET", w.srv+"/v1/scans/"+id, bob, ""); code != 404 {
		t.Errorf("scans.get of another account's scan: %d %v", code, out)
	}
	if code, out := apiCall(t, "GET", w.srv+"/v1/scans/scan-none", alice, ""); code != 404 {
		t.Errorf("scans.get of no scan: %d %v", code, out)
	}

	// distillations.create, over an empty window
	code, out = apiCall(t, "POST", w.srv+"/v1/distillations", alice, `{"since":"1ns"}`)
	if code != 400 || errCode(out) != "invalid" {
		t.Errorf("distillations.create over an empty window: %d %v", code, out)
	}

	// shares.create / shares.delete
	code, out = apiCall(t, "POST", w.srv+"/v1/shares", alice, `{}`)
	want("shares.create with nothing to share", 400, code, out)
	code, out = apiCall(t, "POST", w.srv+"/v1/shares", alice, `{"fact_ids":["`+w.kept+`"],"to":"team"}`)
	if ids, _ := out["fact_ids"].([]any); code != 200 || len(ids) != 1 || out["target"] != "team" {
		t.Errorf("shares.create: %d %v", code, out)
	}
	code, out = apiCall(t, "DELETE", w.srv+"/v1/shares/"+w.kept+"?from=team", alice, "")
	if code != 200 || out["unshared"] != float64(1) || out["message"] == "" {
		t.Errorf("shares.delete: %d %v", code, out)
	}
	code, out = apiCall(t, "DELETE", w.srv+"/v1/shares/"+w.kept, alice, "")
	want("shares.delete of a fact not shared", 404, code, out)
	code, out = apiCall(t, "DELETE", w.srv+"/v1/shares/"+w.kept+"?restage=true", alice, "")
	want("shares.delete restaging a fact id", 400, code, out)

	// share_updates.take
	code, out = apiCall(t, "POST", w.srv+"/v1/share-updates", alice, "")
	if code != 200 || out["auto_shared"] == nil || out["nominations"] == nil {
		t.Errorf("share_updates.take: %d %v", code, out)
	}

	// nominations.forget / nominations.retarget
	code, out = apiCall(t, "POST", w.srv+"/v1/nominations/forget", alice, `{}`)
	want("nominations.forget naming nothing", 400, code, out)
	code, out = apiCall(t, "POST", w.srv+"/v1/nominations/forget", alice, `{"nomination_ids":["n-none"]}`)
	want("nominations.forget of no nomination", 404, code, out)
	code, out = apiCall(t, "POST", w.srv+"/v1/nominations/n-none/retarget", alice, `{"to":""}`)
	want("nominations.retarget of no nomination", 404, code, out)

	// share_history.import
	code, out = apiCall(t, "POST", w.srv+"/v1/share-history/import", alice, `{}`)
	if code != 200 || out["discards"] != float64(0) {
		t.Errorf("share_history.import of nothing: %d %v", code, out)
	}

	// project_grants.create / project_grants.delete
	code, out = apiCall(t, "POST", w.srv+"/v1/projects/team/grants", alice, `{"group":"crew","permission":"rw"}`)
	if code != 200 || out["group"] != "alice/crew" || out["permission"] != "rw" {
		t.Errorf("project_grants.create: %d %v", code, out)
	}
	code, out = apiCall(t, "POST", w.srv+"/v1/projects/default/grants", alice, `{"group":"crew","permission":"r"}`)
	want("project_grants.create on the default project", 400, code, out)
	code, out = apiCall(t, "POST", w.srv+"/v1/projects/nope/grants", alice, `{"group":"crew","permission":"r"}`)
	want("project_grants.create on no project", 404, code, out)
	code, out = apiCall(t, "POST", w.srv+"/v1/projects/team/grants", alice, `{"group":"no-such-group","permission":"r"}`)
	want("project_grants.create for a group that doesn't exist", 404, code, out)
	code, out = apiCall(t, "POST", w.srv+"/v1/projects/team/grants", alice, `{"group":"crew","permission":"x"}`)
	want("project_grants.create with a bad permission", 400, code, out)
	code, out = apiCall(t, "DELETE", w.srv+"/v1/projects/team/grants?group=no-grant-here", alice, "")
	want("project_grants.delete of a grant that doesn't exist", 404, code, out)
	code, out = apiCall(t, "DELETE", w.srv+"/v1/projects/nope/grants", alice, "")
	want("project_grants.delete on a project with no grants (idempotent)", 200, code, out)
	code, out = apiCall(t, "DELETE", w.srv+"/v1/projects/..%2Fx/grants", alice, "")
	want("project_grants.delete on an invalid project name", 400, code, out)

	// shared_projects.list
	code, out = apiCall(t, "GET", w.srv+"/v1/shared-projects", bob, "")
	projects, _ := out["projects"].([]any)
	if code != 200 || out["grouped"] != true || len(projects) != 1 {
		t.Errorf("shared_projects.list for bob: %d %v", code, out)
	}
	if code, out := apiCall(t, "GET", w.srv+"/v1/shared-projects", nil, ""); code != http.StatusUnauthorized {
		t.Errorf("shared_projects.list without credentials: %d %v", code, out)
	}

	// project_grants.delete, last: bob loses alice's project.
	code, out = apiCall(t, "DELETE", w.srv+"/v1/projects/team/grants?group=alice/crew", alice, "")
	if code != 200 || out["project"] != "team" {
		t.Errorf("project_grants.delete: %d %v", code, out)
	}
	if _, out := apiCall(t, "GET", w.srv+"/v1/shared-projects", bob, ""); len(out["projects"].([]any)) != 0 {
		t.Errorf("shared_projects.list after the grant was removed: %v", out)
	}
}

// The scan job table: an account's running scan is returned again, a
// running job is never evicted, and a table full of running jobs refuses.
func TestScanJobTable(t *testing.T) {
	scanJobs.Lock()
	saved := scanJobs.m
	scanJobs.m = map[string]*scanJob{}
	scanJobs.Unlock()
	t.Cleanup(func() { scanJobs.Lock(); scanJobs.m = saved; scanJobs.Unlock() })

	a, running, err := newScanJob("alice")
	if err != nil || running {
		t.Fatalf("first job: %v %v", running, err)
	}
	again, running, err := newScanJob("alice")
	if err != nil || !running || again != a {
		t.Fatalf("a second scan while one runs: got a new job (%v, %v)", running, err)
	}
	a.finish("done", nil, nil)
	a.finish("again", nil, nil) // a second finish is a no-op, not a panic
	if a.snapshot().Message != "done" {
		t.Errorf("a second finish changed the job: %+v", a.snapshot())
	}

	// Fill the table with other accounts' running scans.
	for i := len(scanJobs.m); i < maxScanJobs; i++ {
		j, _, err := newScanJob(fmt.Sprintf("acct-%d", i))
		if err != nil {
			t.Fatal(err)
		}
		_ = j
	}
	// Alice's finished job goes to make room; then nothing more can.
	if _, _, err := newScanJob("bob"); err != nil {
		t.Fatalf("with a finished job to evict: %v", err)
	}
	if lookupScanJob("alice", a.job.ID) != nil {
		t.Error("alice's finished job wasn't the one evicted")
	}
	if _, _, err := newScanJob("carol"); ops.CodeOf(err) != ops.Unavailable {
		t.Errorf("a table full of running scans: err = %v, want unavailable", err)
	}
}
