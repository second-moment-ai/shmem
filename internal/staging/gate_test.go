package staging

import (
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/types"
)

func seedFacts(t *testing.T, dbPath string, n int) {
	t.Helper()
	memDB, err := db.Open(dbPath, llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer memDB.Close()
	for i := 0; i < n; i++ {
		if _, err := memDB.InsertFact(types.Fact{
			ID: types.NewFactID(), Content: "session fact", Source: types.SourceUser,
			Timestamp: time.Now(), CallerUser: "dan",
		}); err != nil {
			t.Fatal(err)
		}
	}
	memDB.Save()
}

func TestShouldScanOptIn(t *testing.T) {
	root := t.TempDir()
	dbPath := filepath.Join(t.TempDir(), "db")
	t.Setenv("SHMEM_SCAN", "")

	// Off by default: even a fresh root with enough new facts must not
	// scan until the user opts in with SHMEM_SHARING=on.
	t.Setenv("SHMEM_SHARING", "")
	seedFacts(t, dbPath, scanDefaultMinFacts)
	if !SharingDisabled() {
		t.Fatal("sharing must be off when SHMEM_SHARING is unset")
	}
	if ShouldScan(root, dbPath, "dan") {
		t.Fatal("ambient scan must not run before the user opts in")
	}

	// Opted in: the same root scans without any further activation step.
	t.Setenv("SHMEM_SHARING", "on")
	if !ShouldScan(root, dbPath, "dan") {
		t.Fatal("ambient scan should run once sharing is enabled")
	}

	// Too few facts: nothing to scan.
	quietDB := filepath.Join(t.TempDir(), "db")
	seedFacts(t, quietDB, 2)
	if ShouldScan(root, quietDB, "dan") {
		t.Fatal("scan should wait for enough new facts")
	}
}

func TestShouldScanRespectsSwitches(t *testing.T) {
	root := t.TempDir()
	dbPath := filepath.Join(t.TempDir(), "db")
	seedFacts(t, dbPath, scanDefaultMinFacts)

	t.Setenv("SHMEM_SHARING", "off")
	if !SharingDisabled() {
		t.Fatal("SHMEM_SHARING=off must disable sharing")
	}
	if ShouldScan(root, dbPath, "dan") {
		t.Fatal("kill switch must stop the ambient scan")
	}
	if _, err := Scan(root, dbPath, nil, time.Time{}, "", "dan", "test"); err != ErrSharingDisabled {
		t.Fatalf("Scan under the kill switch: %v, want ErrSharingDisabled", err)
	}

	t.Setenv("SHMEM_SHARING", "on")
	t.Setenv("SHMEM_SCAN", "off")
	if ShouldScan(root, dbPath, "dan") {
		t.Fatal("SHMEM_SCAN=off must silence the ambient scan")
	}
	if SharingDisabled() {
		t.Fatal("SHMEM_SCAN=off is not the kill switch")
	}
}

// The kill switch's error names the env file of the active root, where
// SHMEM_SHARING is read from, and stays the value callers compare with.
func TestErrSharingDisabledNamesActiveRoot(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	t.Setenv("SHMEM_ROOT", "")
	want := "sharing is off on this machine (set SHMEM_SHARING=on in " + filepath.Join("~", ".shmem", ".env") + " to enable it)"
	if got := ErrSharingDisabled.Error(); got != want {
		t.Errorf("default root: %q, want %q", got, want)
	}

	root := filepath.Join(t.TempDir(), "sandbox")
	t.Setenv("SHMEM_ROOT", root)
	want = "sharing is off on this machine (set SHMEM_SHARING=on in " + filepath.Join(root, ".env") + " to enable it)"
	if got := ErrSharingDisabled.Error(); got != want {
		t.Errorf("another root: %q, want %q", got, want)
	}

	if err := fmt.Errorf("scan: %w", ErrSharingDisabled); !errors.Is(err, ErrSharingDisabled) {
		t.Errorf("errors.Is(%v, ErrSharingDisabled) = false", err)
	}
	if errors.Is(ErrNoServer, ErrSharingDisabled) {
		t.Error("ErrNoServer matches ErrSharingDisabled")
	}
}
