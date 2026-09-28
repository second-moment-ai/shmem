package projects

import (
	"strings"
	"testing"

	"github.com/second-moment-ai/shmem/internal/warn"
)

func captureWarnings(t *testing.T) *strings.Builder {
	t.Helper()
	var buf strings.Builder
	warn.Reset()
	warn.SetOutput(&buf)
	t.Cleanup(func() { warn.Reset() })
	return &buf
}

func TestDBPathOverride(t *testing.T) {
	t.Run("current name wins and stays quiet", func(t *testing.T) {
		buf := captureWarnings(t)
		t.Setenv("SHMEM_DB_PATH", "/new")
		t.Setenv("SHMEM_TREE_PATH", "/old")
		if got := DBPathOverride(); got != "/new" {
			t.Errorf("got %q, want /new", got)
		}
		if buf.String() != "" {
			t.Errorf("no warning expected when the current name supplied the value, got %q", buf)
		}
	})

	t.Run("deprecated name still works, and says so", func(t *testing.T) {
		buf := captureWarnings(t)
		t.Setenv("SHMEM_DB_PATH", "")
		t.Setenv("SHMEM_TREE_PATH", "/old")
		if got := DBPathOverride(); got != "/old" {
			t.Errorf("got %q, want /old — the deprecation window must not break the old name", got)
		}
		if !strings.Contains(buf.String(), "SHMEM_DB_PATH") {
			t.Errorf("warning must name the replacement, got %q", buf)
		}
	})

	t.Run("neither set", func(t *testing.T) {
		t.Setenv("SHMEM_DB_PATH", "")
		t.Setenv("SHMEM_TREE_PATH", "")
		if got := DBPathOverride(); got != "" {
			t.Errorf("got %q, want empty", got)
		}
	})
}

func TestGlobalScopeRequested(t *testing.T) {
	t.Run("current spelling", func(t *testing.T) {
		buf := captureWarnings(t)
		t.Setenv("SHMEM_DEFAULT_PROJECT", GlobalScopeValue)
		t.Setenv("SHMEM_DEFAULT_SCOPE", "")
		if !GlobalScopeRequested() {
			t.Error("SHMEM_DEFAULT_PROJECT=global must request global scope")
		}
		if buf.String() != "" {
			t.Errorf("current spelling must not warn, got %q", buf)
		}
	})

	t.Run("deprecated spelling still works, and says so", func(t *testing.T) {
		buf := captureWarnings(t)
		t.Setenv("SHMEM_DEFAULT_PROJECT", "")
		t.Setenv("SHMEM_DEFAULT_SCOPE", "global")
		if !GlobalScopeRequested() {
			t.Error("SHMEM_DEFAULT_SCOPE=global must keep working during the deprecation window")
		}
		if !strings.Contains(buf.String(), "SHMEM_DEFAULT_PROJECT=ALL") {
			t.Errorf("warning must name the replacement, got %q", buf)
		}
	})

	// The sentinel must not be a legal project name. "global" is one, and
	// reserving it would silently widen reads from that project to every
	// project for anyone who had created it.
	t.Run("a legal project name is never the sentinel", func(t *testing.T) {
		t.Setenv("SHMEM_DEFAULT_SCOPE", "")
		for _, name := range []string{"shmem", "global", "all", "none"} {
			t.Setenv("SHMEM_DEFAULT_PROJECT", name)
			if GlobalScopeRequested() {
				t.Errorf("SHMEM_DEFAULT_PROJECT=%q was read as a request for global scope; "+
					"it is a valid project name and must stay a tag", name)
			}
			if err := ValidateProjectName(name); err != nil {
				t.Errorf("precondition: %q should be a valid project name: %v", name, err)
			}
		}
	})

	t.Run("the sentinel cannot be a project name", func(t *testing.T) {
		if err := ValidateProjectName(GlobalScopeValue); err == nil {
			t.Errorf("GlobalScopeValue %q must be rejected as a project name, or it can collide",
				GlobalScopeValue)
		}
	})
}
