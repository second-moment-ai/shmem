package cli

import (
	"context"
	"testing"

	"github.com/second-moment-ai/shmem/internal/remotes"
)

// An unset SHMEM_CALLER_USER must not block a share. It is optional on
// every other write path, and the server normalizes an empty
// caller_user to the token, so demanding it here would break hosted
// users who never set it.
func TestWarnOnIdentityMismatchAllowsUnsetStamp(t *testing.T) {
	t.Setenv("SHMEM_ROOT", t.TempDir())
	t.Setenv("SHMEM_CALLER_USER", "")
	// Unreachable host: resolveIdentity's whoami fails, which must
	// still not block — the server stays the authority.
	if err := remotes.Add("origin", "https://127.0.0.1:1/mcp", "tok"); err != nil {
		t.Fatalf("remotes.Add: %v", err)
	}

	if err := warnOnIdentityMismatch(context.Background()); err != nil {
		t.Errorf("an unset author stamp must not block a share, got: %v", err)
	}
}

// With no remote there is no account to compare against, so the check
// is a no-op and must never reach the network.
func TestWarnOnIdentityMismatchLocalOnly(t *testing.T) {
	t.Setenv("SHMEM_ROOT", t.TempDir())
	t.Setenv("SHMEM_CALLER_USER", "sparks@sandcircle")

	if err := warnOnIdentityMismatch(context.Background()); err != nil {
		t.Errorf("local-only share must not be blocked, got: %v", err)
	}
}

func TestIdentityReportMismatch(t *testing.T) {
	tests := []struct {
		name string
		r    identityReport
		want bool
	}{
		{"differing identities", identityReport{LocalUser: "sparks@sandcircle", Account: "sparks"}, true},
		{"same identity", identityReport{LocalUser: "sparks", Account: "sparks"}, false},
		// Absence of evidence is not evidence of a problem: an unknown
		// account must not be reported as a mismatch.
		{"unknown account", identityReport{LocalUser: "sparks@sandcircle"}, false},
		{"unset local stamp", identityReport{Account: "sparks"}, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.r.Mismatch(); got != tc.want {
				t.Errorf("Mismatch() = %v, want %v", got, tc.want)
			}
		})
	}
}
