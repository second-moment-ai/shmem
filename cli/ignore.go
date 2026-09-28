package cli

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/spf13/cobra"

	"github.com/second-moment-ai/shmem/internal/ignore"
)

// `shmem ignore` subcommands let users inspect and regenerate the
// default .shmemignore that `shmem init` installs (issue #118 follow-on).
// Useful when:
//   - You want to seed a per-project rule file under
//     ~/.shmem/projects/<tag>/.shmemignore — pipe `shmem ignore defaults`
//     into it.
//   - You hand-edited the global file, broke something, and want the
//     factory defaults back — `shmem ignore install --force`.
//   - You want to audit what shmem auto-redacts before trusting it
//     with sensitive data — `shmem ignore defaults` prints the rules.

func newIgnoreCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "ignore",
		Short: "Inspect and manage .shmemignore credential filters",
		Long: `shmem filters fact content through .shmemignore rules before storage
to scrub credentials. ` + "`" + `shmem init` + "`" + ` writes a sensible default on
first install. These subcommands let you regenerate or audit it.

See https://shmem.secondmoment.ai/docs/latest/get-started/#filtering-secrets
for the file format.`,
	}
	cmd.AddCommand(newIgnoreDefaultsCmd(), newIgnoreInstallCmd())
	return cmd
}

func newIgnoreDefaultsCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "defaults",
		Short: "Print the default .shmemignore rules to stdout",
		Long: `Prints the rules shmem installs on first init. Useful for:

  # Seed a per-project ignore (rules merge with the global ones)
  mkdir -p ~/.shmem/projects/my-project
  shmem ignore defaults > ~/.shmem/projects/my-project/.shmemignore

  # Append the latest defaults to a hand-customized file
  shmem ignore defaults >> ~/.shmem/.shmemignore

  # Just review what gets redacted
  shmem ignore defaults | less`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			fmt.Print(ignore.DefaultGlobalRules)
			return nil
		},
	}
}

func newIgnoreInstallCmd() *cobra.Command {
	var force bool
	cmd := &cobra.Command{
		Use:   "install",
		Short: "Write the default rules to ~/.shmem/.shmemignore",
		Long: `Writes the default credential-filter rules to ~/.shmem/.shmemignore.

By default, refuses to overwrite an existing file — pass --force to
clobber. Without --force, behaves identically to the implicit install
that ` + "`" + `shmem init` + "`" + ` performs (idempotent no-op if a file already
exists).`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			path := ignore.GlobalPath()
			if !force {
				created, _, err := ignore.EnsureGlobalDefault()
				if err != nil {
					return err
				}
				if !created {
					return fmt.Errorf("%s already exists; pass --force to overwrite", path)
				}
				fmt.Printf("Wrote defaults to %s.\n", path)
				return nil
			}
			// --force: overwrite. Same write logic as EnsureGlobalDefault
			// but skips the existence check.
			if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
				return fmt.Errorf("create %s: %w", filepath.Dir(path), err)
			}
			if err := os.WriteFile(path, []byte(ignore.DefaultGlobalRules), 0600); err != nil {
				return fmt.Errorf("write %s: %w", path, err)
			}
			fmt.Printf("Overwrote %s with defaults.\n", path)
			return nil
		},
	}
	cmd.Flags().BoolVar(&force, "force", false, "Overwrite an existing .shmemignore")
	return cmd
}
