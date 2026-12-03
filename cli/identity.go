package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/second-moment-ai/shmem/internal/caller"
	"github.com/second-moment-ai/shmem/internal/loginflow"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/remotes"
	"github.com/second-moment-ai/shmem/internal/store"
)

// openActiveFactStore opens the fact store of the active database. The
// store lives in the "facts" subdirectory of the DB path — the layout
// db.Open uses. Opening the DB path itself would silently CREATE an
// empty sibling store (<db>/shmem.db) and read zero facts from it,
// which made whoami's owner listing and migrate-owner-identity no-ops.
func openActiveFactStore() (*store.FactStore, error) {
	dbPath := projects.GetActiveDBPath()
	if _, err := os.Stat(dbPath); err != nil {
		return nil, fmt.Errorf("open database at %s: %w", dbPath, err)
	}
	return store.Open(filepath.Join(dbPath, "facts"))
}

// Caller identity has two distinct roles, and conflating them was a real
// bug (a share failed on its final write because the author stamp was
// compared against the account):
//
//   - the AUTHOR stamp (SHMEM_CALLER_USER), stamped on every fact this
//     machine writes. Routinely device-qualified — "alice@laptop" — and
//     that is useful provenance worth keeping.
//   - the ACCOUNT identity, which the hosted server derives from the
//     bearer token. It is what authorization is checked against.
//
// They are NOT reconcilable by parsing: an account identity may itself
// contain "@" (an email). So the account is discovered from the server
// via whoami, and a mismatch is reported rather than guessed at.

// identityReport is the resolved view of both identities.
type identityReport struct {
	LocalUser  string // SHMEM_CALLER_USER — the author stamp
	LocalAgent string // the caller-agent label this process stamps
	Account    string // account identity on the default remote ("" if unknown)
	Hosted     bool   // a default remote is configured
	// Unsupported marks a remote too old to answer whoami. The account
	// stays unknown; sharing still works, we just cannot pre-verify.
	Unsupported bool
	Err         error // whoami failed for some other reason (network, auth)
}

// resolveIdentity reads the local author stamp and, when a remote is
// configured, asks it which account we authenticate as.
func resolveIdentity(ctx context.Context) identityReport {
	r := identityReport{
		LocalUser:  os.Getenv("SHMEM_CALLER_USER"),
		LocalAgent: caller.Agent(),
		Hosted:     hostedEnabled(),
	}
	if !r.Hosted {
		return r
	}
	account, err := callRemoteTool(ctx, "whoami", map[string]any{})
	if err != nil {
		if isUnknownToolErr(err) {
			r.Unsupported = true
			return r
		}
		r.Err = err
		return r
	}
	r.Account = strings.TrimSpace(account)
	// Persist for write paths: hooks stamp owner_user from this cache
	// (sync.Config.Account) without paying a whoami per process.
	cacheAccountIdentity(r.Account)
	return r
}

// cacheAccountIdentity stores a freshly-learned account identity in the
// default remote's sync state (loginflow.CacheAccount). Best-effort.
func cacheAccountIdentity(account string) {
	store, err := remotes.Load()
	if err != nil {
		return
	}
	if r, ok := store.DefaultRemote(); ok {
		loginflow.CacheAccount(r.URL, account)
	}
}

// isUnknownToolErr matches the SDK's untyped "tool doesn't exist" error
// so an older remote degrades to "unknown" instead of a hard failure.
func isUnknownToolErr(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	for _, s := range []string{"unknown tool", "tool not found", "no such tool", "method not found"} {
		if strings.Contains(msg, s) {
			return true
		}
	}
	return false
}

// Mismatch reports a known-bad pairing: we learned the account identity
// and the local author stamp is not it. Unknown accounts are not
// mismatches — absence of evidence is not evidence of a problem.
func (r identityReport) Mismatch() bool {
	return r.Account != "" && r.LocalUser != "" && r.Account != r.LocalUser
}

// ErrIdentityMismatch is returned by requireShareableIdentity.
var ErrIdentityMismatch = errors.New("caller identity does not match your account identity")

// explain renders the actionable fix for a mismatch. Both spellings are
// legitimate on their own — the device suffix is real provenance — so the
// guidance is to backfill owner_user, never to rewrite authorship.
func (r identityReport) explain() string {
	var b strings.Builder
	fmt.Fprintf(&b, "Your facts are authored as %q but your account on this server is %q.\n", r.LocalUser, r.Account)
	b.WriteString("\nShares still work: the author is canonicalized to your account on push,\n")
	b.WriteString("and the device-qualified stamp is preserved as provenance metadata.\n")
	b.WriteString("But locally owner_user still holds the device-qualified spelling, so\n")
	b.WriteString("`--mine` and other owner filters will disagree with your account.\n\n")
	b.WriteString("Backfill owner_user (authorship is left untouched):\n\n")
	fmt.Fprintf(&b, "  shmem admin migrate-owner-identity --to %q --from %q            # dry-run\n", r.Account, r.LocalUser)
	fmt.Fprintf(&b, "  shmem admin migrate-owner-identity --to %q --from %q --execute\n", r.Account, r.LocalUser)
	return b.String()
}

// driftAdvice is whoami's advice for facts still owned by the author
// stamp: renamable ones the migration can move, unreadable ones (their
// metadata isn't valid JSON) it can't.
func (r identityReport) driftAdvice(renamable int, unreadable []string) string {
	if renamable > 0 || len(unreadable) == 0 {
		return r.explain()
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Your facts are authored as %q but your account on this server is %q.\n", r.LocalUser, r.Account)
	fmt.Fprintf(&b, "The only facts still owned by %q are %s with unreadable metadata\n", r.LocalUser, loginflow.Count(len(unreadable), "fact", "facts"))
	b.WriteString("(not valid JSON), and those can't be renamed. Delete them, or repair\n")
	b.WriteString("their metadata by hand and run `shmem whoami` again:\n\n")
	fmt.Fprintf(&b, "  shmem delete %s\n", strings.Join(unreadable, " "))
	return b.String()
}

// warnOnIdentityMismatch is the share pre-flight. It runs BEFORE any
// distillation or staging work, because a surprise about identity is
// worth raising before an LLM call is spent — but it does not block:
// the push canonicalizes the author, so a mismatch is a local
// inconsistency to clean up, not a reason to refuse the share.
func warnOnIdentityMismatch(ctx context.Context) error {
	r := resolveIdentity(ctx)
	if !r.Hosted {
		return nil
	}
	// An unset author stamp is NOT a problem to raise here. The server
	// normalizes an empty caller_user to the token, and the stamp is
	// optional on every other write path (shmem add and the importers
	// all tolerate it), so demanding it would block shares that worked
	// before this check existed.
	if r.LocalUser == "" {
		return nil
	}
	switch {
	case r.Unsupported:
		fmt.Fprintln(os.Stderr, "warning: remote is too old to report your account identity; the author stamp is sent as-is and the server may reject it")
	case r.Err != nil:
		fmt.Fprintf(os.Stderr, "warning: could not verify your account identity: %v\n", r.Err)
	case r.Mismatch() && stampDrift(r.LocalUser) != 0:
		fmt.Fprintf(os.Stderr, "warning: %v\n\n%s\n", ErrIdentityMismatch, r.explain())
	}
	return nil
}

// stampDrift counts local facts still owned by the author stamp — the
// part of a mismatch that is actionable. A differing stamp alone is
// expected device provenance, so once the backfill is done (0) there
// is nothing to warn about; whoami applies the same test. A readable
// store with no locally-authored facts (a fresh machine, or one holding
// only replicas) has nothing to backfill either, so it counts as 0.
// Returns -1 only when the store can't be read, which callers treat as
// "may drift".
func stampDrift(localUser string) int {
	counts, _, _, err := ownerCounts()
	if err != nil {
		return -1
	}
	return counts[localUser]
}
