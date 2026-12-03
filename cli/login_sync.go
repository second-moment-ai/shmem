package cli

import (
	"github.com/spf13/cobra"

	"github.com/second-moment-ai/shmem/internal/loginflow"
	"github.com/second-moment-ai/shmem/internal/remotes"
	shsync "github.com/second-moment-ai/shmem/internal/sync"
)

// newSyncCmd is `shmem sync --background`: a sign-in's upload and
// catch-up, run detached by the MCP login tool so they finish after the
// agent session that signed in has ended. Hidden: people sign in with
// `shmem login`, which runs the same steps in line.
func newSyncCmd() *cobra.Command {
	var background, first, upload bool
	cmd := &cobra.Command{
		Use:    "sync",
		Short:  "Run a sign-in's first upload and catch-up (used by the MCP login tool)",
		Hidden: true,
		Args:   cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runLoginSync(first, upload)
		},
	}
	cmd.Flags().BoolVar(&background, "background", false, "Run quietly, as a detached process")
	cmd.Flags().BoolVar(&first, "first", false, "A first sync with the account: also fetch its older history")
	cmd.Flags().BoolVar(&upload, "upload", false, "Upload this machine's memory first, leaving out local-only projects")
	return cmd
}

// runLoginSync syncs with the default remote as a first login would,
// quietly: nobody watches a detached process, and the next read or
// prompt retries whatever fails.
func runLoginSync(first, upload bool) error {
	s, err := remotes.Load()
	if err != nil {
		return nil
	}
	r, ok := s.DefaultRemote()
	if !ok {
		return nil
	}
	res := &loginflow.Result{Name: r.Name, URL: r.URL, Account: shsync.CachedAccount(r.Name), FirstSync: first}
	syncAfterLogin(res, upload, nil, firstSyncOutput{})
	return nil
}
