package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/second-moment-ai/shmem/internal/config"
	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/remotes"
	shsync "github.com/second-moment-ai/shmem/internal/sync"
)

// `shmem remote` subcommands manage ~/.shmem/remotes.json — the list
// of configured remote shmem servers this client knows about. One
// remote is the default; the sync orchestrator (writes-push,
// reads-pull) uses it unless `--remote <name>` overrides on push/pull.

func newRemoteCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "remote",
		Short: "Manage remote shmem servers",
		Long: `Register, list, and remove remote shmem servers. Configuration
lives at ` + config.RootLabel("remotes.json") + ` (file mode 0600). The first remote
added becomes the default; subsequent reads/writes route to it
unless an explicit --remote flag overrides.`,
	}
	cmd.AddCommand(
		newRemoteAddCmd(),
		newRemoteListCmd(),
		newRemoteRemoveCmd(),
		newRemoteShowCmd(),
		newRemoteSetDefaultCmd(),
		newRemoteSetTokenCmd(),
	)
	return cmd
}

func newRemoteAddCmd() *cobra.Command {
	var token string
	var noPush bool
	cmd := &cobra.Command{
		Use:   "add <name> <url>",
		Short: "Register a new remote",
		Long: `Add a remote shmem server. The first remote added becomes the
default automatically.

After registering, any existing local facts are uploaded to the new remote
so it starts fully in sync. Pass --no-push to skip the initial upload (e.g.,
when setting up a fresh client that will pull, not push).

--token - reads the token from stdin, which keeps it out of the process
list.

Example:
  shmem remote add origin https://shmem.example.com/mcp --token sk-...`,
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := args[0]
			url := args[1]
			if token == "-" {
				t, err := readToken(cmd)
				if err != nil {
					return err
				}
				token = t
			}
			if err := remotes.Add(name, url, token); err != nil {
				return err
			}
			s, _ := remotes.Load()
			fmt.Printf("Added remote %q → %s\n", name, url)
			if s.Default == name {
				fmt.Printf("Set as default.\n")
			}

			if noPush {
				return nil
			}
			uploadLocalFacts(name)
			return nil
		},
	}
	cmd.Flags().StringVar(&token, "token", "", "Bearer token for the remote (required; - reads it from stdin)")
	_ = cmd.MarkFlagRequired("token")
	cmd.Flags().BoolVar(&noPush, "no-push", false, "Skip uploading existing local facts to the new remote")
	return cmd
}

func newRemoteSetTokenCmd() *cobra.Command {
	var switchAccount bool
	cmd := &cobra.Command{
		Use:   "set-token <name> [token]",
		Short: "Replace a remote's bearer token",
		Long: `Replace the bearer token of an existing remote, keeping its URL and
whether it is the default. Pass the token as an argument, or omit it (or
pass -) to read it from stdin, which keeps it out of the process list.

The server checks the new token first: one it rejects changes nothing, and
one for a different account than this store syncs as is refused unless
--switch-account says to move the store to that account. A remote signed in
with ` + "`shmem login`" + ` ends that session and uses the new token from then on.

Apps that give each session a short-lived key install every new key this
way:

  echo "$SESSION_KEY" | shmem remote set-token origin`,
		Args: cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			token := "-"
			if len(args) == 2 {
				token = args[1]
			}
			if token == "-" {
				t, err := readToken(cmd)
				if err != nil {
					return err
				}
				token = t
			}
			return runSetToken(cmd.Context(), cmd.OutOrStdout(), args[0], token, switchAccount)
		},
	}
	cmd.Flags().BoolVar(&switchAccount, "switch-account", false, "Accept a token for a different account than this store syncs as")
	return cmd
}

// runSetToken checks token against the remote's server, then installs
// it. Like login, it won't silently move a store to another account:
// that would upload the old account's pending writes to the new one and
// resume pulls at the old account's cursors.
func runSetToken(ctx context.Context, out io.Writer, name, token string, switchAccount bool) error {
	if token == "" {
		return fmt.Errorf("%w: token is required", remotes.ErrInvalidToken)
	}
	store, err := remotes.Load()
	if err != nil {
		return err
	}
	current, ok := store.Get(name)
	if !ok {
		return fmt.Errorf("%w: %q", remotes.ErrNotFound, name)
	}
	prevAccount := shsync.CachedAccount(name)
	account, err := callToolOn(ctx, remotes.Remote{Name: name, URL: current.URL, Token: token}, "whoami", map[string]any{})
	switch {
	case err != nil && isUnknownToolErr(err):
		account = ""
	case err != nil:
		return fmt.Errorf("%s rejected the new token: %v\nNothing changed", current.URL, err)
	}
	account = strings.TrimSpace(account)
	switching := prevAccount != "" && account != "" && account != prevAccount
	if switching && !switchAccount {
		return fmt.Errorf("not switched: the new token is for %s, but this store syncs as %s.\nTo move this store to %s anyway: shmem remote set-token %s --switch-account", account, prevAccount, account, name)
	}

	prev, err := remotes.SetToken(name, token)
	if err != nil {
		return err
	}
	endSession(ctx, prev)
	if switching {
		fmt.Fprintf(os.Stderr, "note: this store synced as %s; it now syncs as %s.\n", prevAccount, account)
		if err := shsync.ResetAccountState(name, account); err != nil {
			fmt.Fprintf(os.Stderr, "warning: resetting sync state: %v\n", err)
		}
	}
	if name == store.Default {
		// Hooks stamp owner_user from the cached account of the default
		// remote.
		cacheAccountIdentity(account)
	}
	fmt.Fprintf(out, "Updated the token for remote %q.\n", name)
	return nil
}

// readToken reads a bearer token from stdin.
func readToken(cmd *cobra.Command) (string, error) {
	b, err := io.ReadAll(io.LimitReader(cmd.InOrStdin(), 64<<10))
	if err != nil {
		return "", fmt.Errorf("read token from stdin: %w", err)
	}
	return strings.TrimSpace(string(b)), nil
}

func newRemoteListCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List configured remotes",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := remotes.Load()
			if err != nil {
				return err
			}
			rs := s.List()
			if len(rs) == 0 {
				fmt.Println("This machine isn't signed in, so its memory stays here.")
				fmt.Println("To sync it with your account: shmem login")
				return nil
			}
			// Two columns: marker + name on the left, URL + token on the right.
			for _, r := range rs {
				marker := "  "
				if r.Name == s.Default {
					marker = "* "
				}
				fmt.Printf("%s%s\t%s\ttoken=%s\n", marker, r.Name, r.URL, r.RedactedToken())
			}
			return nil
		},
	}
}

func newRemoteRemoveCmd() *cobra.Command {
	return &cobra.Command{
		Use:     "remove <name>",
		Aliases: []string{"rm"},
		Short:   "Remove a remote",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := args[0]
			r, err := remotes.Take(name)
			if err != nil {
				return err
			}
			// A signed-in remote's session ends with it.
			endSession(cmd.Context(), r)
			fmt.Printf("Removed remote %q.\n", name)
			// If the removed entry was the default and another was promoted,
			// tell the user — easier than making them re-check `remote list`.
			s, _ := remotes.Load()
			if s != nil && s.Default != "" {
				fmt.Printf("Default is now %q.\n", s.Default)
			} else if s != nil && len(s.Remotes) == 0 {
				fmt.Println("No remotes remaining; hosted-mode is now off.")
			}
			return nil
		},
	}
}

func newRemoteShowCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "show [name]",
		Short: "Show full details for a remote (including token)",
		Long: `Print URL + bearer token for the named remote. With no name,
shows the default remote. The token is printed unredacted — use with
care (will end up in shell history / scrollback).`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := ""
			if len(args) == 1 {
				name = args[0]
			}
			s, err := remotes.Load()
			if err != nil {
				return err
			}
			r, ok := s.Get(name)
			if !ok {
				if name == "" {
					return errors.New("this machine isn't signed in to a shmem server. To sign in: shmem login")
				}
				return fmt.Errorf("remote %q not found", name)
			}
			fmt.Printf("Name:    %s\n", r.Name)
			fmt.Printf("URL:     %s\n", r.URL)
			if r.Session != nil {
				fmt.Printf("Auth:    %s, via shmem login\n", strings.Trim(r.RedactedToken(), "()"))
			} else {
				fmt.Printf("Token:   %s\n", r.Token)
			}
			fmt.Printf("Added:   %s\n", r.AddedAt.Format("2006-01-02 15:04:05 UTC"))
			if r.Name == s.Default {
				fmt.Printf("Default: yes\n")
			}
			return nil
		},
	}
}

func newRemoteSetDefaultCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "set-default <name>",
		Short: "Change which remote is the default for sync operations",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := args[0]
			if err := remotes.SetDefault(name); err != nil {
				return err
			}
			fmt.Printf("Default remote is now %q.\n", name)
			return nil
		},
	}
}

// uploadLocalFacts pushes every local fact to a newly configured remote
// so it starts in sync. Silent when the local DB is empty (a fresh
// install); failures are warnings, since `shmem push --all` retries.
func uploadLocalFacts(name string) {
	memDB, err := db.Open(projects.GetActiveDBPath(), llm.NewMockLLM(), nil)
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: could not open local DB to check fact count: %v\n", err)
		return
	}
	count, err := memDB.Store.Len()
	memDB.Close()
	if err != nil || count == 0 {
		return
	}
	fmt.Printf("\nUploading %d local facts to %q...\n", count, name)
	if pushErr := runPushAll(name, 100, 4, nil); pushErr != nil {
		fmt.Fprintf(os.Stderr, "warning: initial upload failed: %v\n", pushErr)
		fmt.Fprintf(os.Stderr, "Re-run `shmem push --all` to retry (idempotent).\n")
	}
}
