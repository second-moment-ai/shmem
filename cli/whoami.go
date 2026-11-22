package cli

import (
	"fmt"

	"github.com/spf13/cobra"
)

func newWhoamiCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "whoami",
		Short: "Show your author identity, your account identity, and whether they agree",
		Long: `Prints the two identities shmem tracks and whether they line up.

  author stamp   SHMEM_CALLER_USER — stamped on every fact this machine
                 writes. Often device-qualified ("alice@laptop"), which
                 is useful provenance.
  account        who your token authenticates as on the hosted server.
                 Authorization — including every share — is checked
                 against this.

They may legitimately differ, but a fact can only be shared when its
owner_user names the ACCOUNT. When they disagree, this command prints
the backfill that fixes it.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			r := resolveIdentity(cmd.Context())

			fmt.Printf("author stamp:  %s\n", orUnset(r.LocalUser))
			fmt.Printf("author agent:  %s\n", orUnset(r.LocalAgent))

			switch {
			case !r.Hosted:
				fmt.Println("account:       (not signed in; to sign in: shmem login)")
			case r.Unsupported:
				fmt.Println("account:       (unknown — remote predates `whoami`)")
			case r.Err != nil:
				fmt.Printf("account:       (unknown — %v)\n", r.Err)
			default:
				fmt.Printf("account:       %s\n", r.Account)
			}

			// Report the DB state too: the author stamp is only a proxy
			// for what is actually stored, and after a partial backfill
			// the two can disagree.
			drift := -1 // facts owned by the author stamp; -1 = unknown
			renamable, unreadable := 0, []string(nil)
			if r.Account != "" {
				counts, replicas, malformed, err := ownerCounts()
				if err == nil && len(counts)+len(malformed) > 0 {
					stale := 0
					for owner, n := range counts {
						if owner != r.Account {
							stale += n
						}
					}
					// A row owned by the stamp whose metadata can't be read
					// can't be renamed either: still drift, said plainly.
					renamable = counts[r.LocalUser]
					drift = renamable + malformed[r.LocalUser]
					if renamable == 0 && malformed[r.LocalUser] > 0 {
						unreadable = malformedIDs(r.LocalUser)
					}
					// Pulled from this account's other machines: replicas,
					// but owned by the account all the same.
					fmt.Printf("\nfacts owned by %q: %d\n", r.Account, counts[r.Account]+replicas[r.Account])
					if stale > 0 {
						fmt.Printf("facts owned by another identity: %d  (owner filters won't match them)\n", stale)
					}
					// Replicas are other accounts' facts by design, not
					// a backlog to fix — call them out separately so
					// they don't read as a problem.
					if n := othersReplicas(replicas, r.Account); n > 0 {
						fmt.Printf("replicated from other accounts: %d  (left as-is)\n", n)
					}
					if n := malformed[r.LocalUser]; n > 0 {
						fmt.Printf("facts owned by %q with unreadable metadata: %d  (can't be renamed until the metadata is fixed)\n", r.LocalUser, n)
					}
				}
			}

			if r.Mismatch() {
				fmt.Println()
				// A differing stamp is expected device provenance; what
				// makes it ACTIONABLE is facts still owned by the stamp.
				// After a completed backfill, report done and exit zero
				// so scripts can gate on real drift, not the permanent
				// spelling difference.
				if drift == 0 {
					fmt.Printf("Author stamp and account differ — that's expected device provenance.\nowner_user is fully backfilled (no facts owned by the stamp); nothing to do.\n")
					return nil
				}
				fmt.Print(r.driftAdvice(renamable, unreadable))
				// Unresolved drift (or an unreadable store) is a real
				// misconfiguration — exit non-zero for scripts.
				return ErrIdentityMismatch
			}
			if r.Account != "" {
				fmt.Println("\nIdentities agree — shares will attribute correctly.")
			}
			return nil
		},
		SilenceUsage: true,
	}
	return cmd
}

func orUnset(s string) string {
	if s == "" {
		return "(unset)"
	}
	return s
}

// malformedIDs lists the IDs of owner's facts whose metadata can't be
// read, or nil if the store can't be read.
func malformedIDs(owner string) []string {
	s, err := openActiveFactStore()
	if err != nil {
		return nil
	}
	defer s.Close()
	ids, err := s.MalformedIDs(owner)
	if err != nil {
		return nil
	}
	out := make([]string, len(ids))
	for i, id := range ids {
		out[i] = string(id)
	}
	return out
}

// ownerCounts tallies facts by owner_user in the active database,
// separating locally-authored facts from replicas of other accounts',
// and counting apart those whose metadata can't be read.
func ownerCounts() (local, replica, malformed map[string]int, err error) {
	s, err := openActiveFactStore()
	if err != nil {
		return nil, nil, nil, err
	}
	defer s.Close()
	if local, replica, err = s.OwnerCounts(); err != nil {
		return nil, nil, nil, err
	}
	malformed, err = s.MalformedOwners()
	return local, replica, malformed, err
}
