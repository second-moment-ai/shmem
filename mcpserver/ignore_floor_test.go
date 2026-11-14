package mcpserver

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/types"
)

const testAWSKey = "AKIAIOSFODNN7EXAMPLE"

// insertRaw stores a fact as-is, skipping capture filtering, so the share
// filters are what's under test.
func insertRaw(t *testing.T, ws sharingWorkspace, content, project string) types.FactID {
	t.Helper()
	memDB := openRoot(t, ws)
	id, err := memDB.InsertFact(types.Fact{
		ID: types.NewFactID(), Content: content, Source: types.SourceUser,
		Timestamp: time.Now(), CallerUser: "alice@laptop", Project: project,
	})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func sharedContent(t *testing.T, ws sharingWorkspace, ids []string) string {
	t.Helper()
	fids := make([]types.FactID, len(ids))
	for i, id := range ids {
		fids[i] = types.FactID(id)
	}
	facts, err := openRoot(t, ws).Store.GetMany(fids)
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	for _, f := range facts {
		b.WriteString(f.Content + "\n")
	}
	return b.String()
}

// An account root on a multi-account server has no .shmemignore of its
// own; sharing from it still applies the built-in credential rules.
func TestServerShareAppliesBuiltinRulesWithoutAccountFile(t *testing.T) {
	alice, _ := sharingAccounts(t)
	if _, err := os.Stat(filepath.Join(alice.Root(), ".shmemignore")); !os.IsNotExist(err) {
		t.Fatalf("test needs an account root without .shmemignore (stat: %v)", err)
	}
	id := insertRaw(t, alice, "deploy uses "+testAWSKey, "")

	res, err := alice.Pub.Share([]string{string(id)}, "team")
	if err != nil {
		t.Fatalf("share: %v", err)
	}
	if len(res.RedactionNotes) != 1 {
		t.Fatalf("want one redaction, got %v", res.RedactionNotes)
	}
	if got := sharedContent(t, alice, res.FactIDs); strings.Contains(got, testAWSKey) {
		t.Errorf("shared content kept the key: %q", got)
	}
}

// Rules in the project a fact came from apply when it's shared into a
// different project, including rules added after the fact was captured.
func TestServerShareAppliesSourceProjectRules(t *testing.T) {
	alice, _ := sharingAccounts(t)
	mkTestProject(t, alice.Root(), "billing")
	id := insertRaw(t, alice, "CLIENT-7 hit the retry storm", "billing")
	if err := os.WriteFile(filepath.Join(alice.Root(), "projects", "billing", ".shmemignore"), []byte("s/CLIENT-[0-9]+/[CLIENT]/g\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	res, err := alice.Pub.Share([]string{string(id)}, "team")
	if err != nil {
		t.Fatalf("share: %v", err)
	}
	if got := sharedContent(t, alice, res.FactIDs); strings.Contains(got, "CLIENT-7") || !strings.Contains(got, "[CLIENT]") {
		t.Errorf("source project rule didn't apply: %q", got)
	}
}

// A connector write on a multi-account server is filtered by the writing
// account's rules and the built-in rules, not by the server process's
// own root.
func TestServerWriteUsesAccountRulesAndBuiltin(t *testing.T) {
	alice, _ := sharingAccounts(t)
	if err := os.WriteFile(filepath.Join(alice.Root(), ".shmemignore"), []byte("s/hunter2/[PW]/g\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	l := newTestLLM()
	scope := RequestScope{Root: alice.Root(), User: "alice"}
	if _, err := AddMemory(l, scope, "login hunter2 key "+testAWSKey, "user", types.CallerIdentity{User: "alice@laptop"}); err != nil {
		t.Fatal(err)
	}
	if _, err := AddMemoryBatch(l, scope, []BatchAddFact{{Content: "batch " + testAWSKey}}, types.CallerIdentity{User: "alice@laptop"}); err != nil {
		t.Fatal(err)
	}
	all, err := openRoot(t, alice).Store.All()
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 2 {
		t.Fatalf("want 2 stored facts, got %d", len(all))
	}
	for _, f := range all {
		if strings.Contains(f.Content, testAWSKey) || strings.Contains(f.Content, "hunter2") {
			t.Errorf("stored unfiltered: %q", f.Content)
		}
	}
}

// A batch write filters each fact by the rules of the project it lands
// in, not only the scope's.
func TestServerBatchFiltersPerDestinationProject(t *testing.T) {
	alice, _ := sharingAccounts(t)
	mkTestProject(t, alice.Root(), "billing")
	if err := os.WriteFile(filepath.Join(alice.Root(), "projects", "billing", ".shmemignore"), []byte("s/CLIENT-[0-9]+/[CLIENT]/g\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	scope := RequestScope{Root: alice.Root(), User: "alice"}
	if _, err := AddMemoryBatch(newTestLLM(), scope, []BatchAddFact{{Content: "CLIENT-9 renewal", Project: "billing"}}, types.CallerIdentity{User: "alice@laptop"}); err != nil {
		t.Fatal(err)
	}
	all, err := openRoot(t, alice).Store.All()
	if err != nil || len(all) != 1 {
		t.Fatalf("want one fact: %d %v", len(all), err)
	}
	if strings.Contains(all[0].Content, "CLIENT-9") {
		t.Errorf("billing's rule didn't apply: %q", all[0].Content)
	}
}

// Rule files set on the account through the tools filter its shares.
func TestAccountIgnoreRulesFilterShares(t *testing.T) {
	alice, _ := sharingAccounts(t)
	scope := RequestScope{Root: alice.Root(), User: "alice"}
	if _, err := SetIgnoreRules(scope, "", "s/CODENAME-[A-Z]+/[CODENAME]/g\n", ""); err != nil {
		t.Fatal(err)
	}
	doc, err := GetIgnoreRules(scope)
	if err != nil || len(doc.Files) != 1 || doc.Files[0].Tag != "" {
		t.Fatalf("get: %+v %v", doc, err)
	}
	if _, err := SetIgnoreRules(scope, "", "OTHER\n", ""); err == nil {
		t.Error("a write with a stale version should fail")
	}
	if _, err := SetIgnoreRules(RequestScope{}, "", "X\n", ""); err == nil {
		t.Error("a write without an account should fail")
	}
	if _, err := SetIgnoreRules(RequestScope{User: "carol"}, "", "X\n", ""); err == nil {
		t.Error("an account without its own root shares the server's, and mustn't write its rules")
	}

	id := insertRaw(t, alice, "launch CODENAME-FALCON next week", "")
	res, err := alice.Pub.Share([]string{string(id)}, "team")
	if err != nil {
		t.Fatal(err)
	}
	if got := sharedContent(t, alice, res.FactIDs); strings.Contains(got, "FALCON") {
		t.Errorf("account rule didn't filter the share: %q", got)
	}
}
