package cli

import (
	"fmt"
	"os"
	"sort"

	"github.com/spf13/cobra"
)

func newMigrateOwnerIdentityCmd() *cobra.Command {
	var to string
	var from string
	var execute bool

	cmd := &cobra.Command{
		Use:   "migrate-owner-identity",
		Short: "Repoint owner_user at your account identity so existing facts can be shared",
		Long: `Backfills owner_user — the canonical account identity — on facts that
were written before the account was known.

Locally, owner_user defaults to caller_user (the "writer is owner"
single-player invariant). When caller_user is device-qualified
("alice@laptop") but the hosted account is "alice", every such fact is
unshareable: sharing authorizes against owner_user.

This rewrites owner_user ONLY. caller_user is left exactly as it is, so
authorship and device provenance survive — the device suffix is real
information, not a mistake to erase.

Defaults to a dry-run. Pass --execute to write.

Examples:
  shmem whoami                                            # see both identities
  shmem admin migrate-owner-identity --to alice           # dry-run
  shmem admin migrate-owner-identity --to alice --execute
  shmem admin migrate-owner-identity --to alice --from alice@oldbox --execute`,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runMigrateOwnerIdentity(cmd, from, to, execute)
		},
		SilenceUsage: true,
	}

	cmd.Flags().StringVar(&to, "to", "", "Account identity to set as owner_user (default: discovered via `shmem whoami`)")
	cmd.Flags().StringVar(&from, "from", "", "Only rewrite facts with this owner_user (default: the current SHMEM_CALLER_USER stamp)")
	cmd.Flags().BoolVar(&execute, "execute", false, "Actually rewrite owner_user (default: dry-run)")

	return cmd
}

func runMigrateOwnerIdentity(cmd *cobra.Command, from, to string, execute bool) error {
	// Discover the target from the server when not given: typing your
	// own account name is exactly the step that got this wrong once.
	if to == "" {
		r := resolveIdentity(cmd.Context())
		switch {
		case !r.Hosted:
			return fmt.Errorf("--to is required when no remote is configured (nothing to discover the account identity from)")
		case r.Unsupported:
			return fmt.Errorf("remote predates `whoami` and cannot report your account identity — pass --to explicitly")
		case r.Err != nil:
			return fmt.Errorf("could not ask the remote for your account identity (%w) — pass --to explicitly", r.Err)
		case r.Account == "":
			return fmt.Errorf("remote returned an empty account identity — pass --to explicitly")
		}
		to = r.Account
		fmt.Printf("Account identity (from remote): %s\n\n", to)
	}

	s, err := openActiveFactStore()
	if err != nil {
		return fmt.Errorf("open database: %w", err)
	}
	defer s.Close()

	// Only locally-authored facts are eligible. The unified DB also
	// holds replicas of teammates' facts (swept or pulled from shared
	// projects) whose owner_user is their real account — rewriting
	// those would make their content read as ours.
	counts, replicas, err := s.OwnerCounts()
	if err != nil {
		return fmt.Errorf("read owners: %w", err)
	}
	malformed, err := s.MalformedOwners()
	if err != nil {
		return fmt.Errorf("read owners: %w", err)
	}

	// Decide the source set: an explicit --from, or — by default — ONLY
	// the current author stamp. "Every owner that isn't the target" was
	// a footgun: replicas that predate the `via` marker classify as
	// locally-authored (#455), so the blanket default could rewrite a
	// teammate's facts as ours. Positive evidence only — anything beyond
	// this machine's own stamp needs an explicit --from.
	var sources, skipped []string
	if from != "" {
		if _, ok := counts[from]; !ok {
			if n := malformed[from]; n > 0 {
				return fmt.Errorf("%q owns only facts with unreadable metadata here (%d), which can't be renamed", from, n)
			}
			if n := replicas[from]; n > 0 {
				return fmt.Errorf("%q owns only replicated facts here (%d) — those belong to another account and are never rewritten", from, n)
			}
			return fmt.Errorf("no locally-authored facts have owner_user %q (run `shmem whoami` to see the owners present)", from)
		}
		sources = []string{from}
	} else {
		sources, skipped = defaultMigrateSources(counts, to, os.Getenv("SHMEM_CALLER_USER"))
	}

	if len(sources) == 0 {
		fmt.Printf("Nothing to do — all %d fact(s) under this machine's author stamp already owned by %q.\n", counts[to], to)
		if n := othersReplicas(replicas, to); n > 0 {
			fmt.Printf("(%d replicated fact(s) left alone — they belong to other accounts.)\n", n)
		}
		printSkippedOwners(skipped, counts)
		return nil
	}

	total := 0
	fmt.Printf("owner_user rewrite → %q  (locally-authored facts only)\n\n", to)
	for _, owner := range sources {
		label := owner
		if label == "" {
			label = "(none)"
		}
		fmt.Printf("  %-40s %6d fact(s)\n", label, counts[owner])
		total += counts[owner]
	}
	fmt.Printf("\n  %-40s %6d fact(s)\n", "TOTAL", total)
	if kept := counts[to]; kept > 0 {
		fmt.Printf("  %-40s %6d fact(s) (already correct)\n", "unchanged", kept)
	}
	if n := othersReplicas(replicas, to); n > 0 {
		fmt.Printf("  %-40s %6d fact(s) (other accounts')\n", "skipped — replicated here", n)
	}
	printSkippedOwners(skipped, counts)
	fmt.Println("\ncaller_user is NOT modified — authorship and device provenance are preserved.")

	if !execute {
		fmt.Println("\nDry run. Re-run with --execute to apply.")
		return nil
	}

	if s.ReadOnly() {
		return fmt.Errorf("database is open read-only; cannot rewrite owner_user")
	}

	changed, skippedRows := 0, 0
	for _, owner := range sources {
		n, k, err := s.RenameOwner(owner, to)
		if err != nil {
			return fmt.Errorf("rewrite owner %q: %w", owner, err)
		}
		changed += n
		skippedRows += k
	}
	fmt.Printf("\nRewrote owner_user on %d fact(s) → %q.\n", changed, to)
	if skippedRows > 0 {
		fmt.Printf("Left %d fact(s) whose metadata isn't valid JSON unchanged.\n", skippedRows)
	}
	fmt.Println("Run `shmem whoami` to confirm, then retry your share.")
	return nil
}

// othersReplicas counts replicated facts owned by an account other
// than account. This account's own memory pulled from its other
// machines is a replica too, but not someone else's.
func othersReplicas(replicas map[string]int, account string) int {
	n := 0
	for owner, c := range replicas {
		if owner != account {
			n += c
		}
	}
	return n
}

// defaultMigrateSources picks the owners to rewrite when no --from was
// given: only the current author stamp qualifies. Every other non-target
// owner is returned as skipped — it might be a teammate's pre-`via`
// replica, and only the user can attribute those (#455).
func defaultMigrateSources(counts map[string]int, to, stamp string) (sources, skipped []string) {
	for owner := range counts {
		if owner == to {
			continue
		}
		if owner == stamp && stamp != "" {
			sources = append(sources, owner)
		} else {
			skipped = append(skipped, owner)
		}
	}
	sort.Strings(sources)
	sort.Strings(skipped)
	return sources, skipped
}

// printSkippedOwners lists non-target owners the default run left alone
// and how to migrate one deliberately.
func printSkippedOwners(skipped []string, counts map[string]int) {
	if len(skipped) == 0 {
		return
	}
	fmt.Println("\nLeft untouched (not this machine's author stamp — could be another")
	fmt.Println("account's pre-migration replicas; migrate one deliberately with --from):")
	for _, owner := range skipped {
		label := owner
		if label == "" {
			label = "(none)"
		}
		fmt.Printf("  %-40s %6d fact(s)\n", label, counts[owner])
	}
}
