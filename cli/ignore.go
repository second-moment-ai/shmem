package cli

import (
	"context"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/second-moment-ai/shmem/internal/config"
	"github.com/second-moment-ai/shmem/internal/ignore"
	"github.com/second-moment-ai/shmem/internal/ignoresync"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/shareclient"
)

// `shmem ignore` shows the .shmemignore rules that apply and syncs them
// with the signed-in account; its subcommands print the built-in rules
// and write a fresh global file.

func newIgnoreCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "ignore",
		Short: "Show and manage .shmemignore filter rules",
		Long: `shmem filters what it saves and what you share through .shmemignore
rules: your own, in ` + config.RootLabel(".shmemignore") + ` and per project in
` + config.RootLabel("projects", "<tag>", ".shmemignore") + `, then shmem's built-in credential
filters, which always apply.

Signed in, your rule files belong to your account: they sync on every
shmem sync, filter what you share and what your connectors save, and
reach your other machines. Edit the files directly.

With no subcommand, syncs and shows the rules that apply.

See https://shmem.secondmoment.ai/docs/latest/get-started/#filtering-what-gets-captured-shmemignore
for the file format.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runIgnoreStatus(cmd.Context(), os.Stdout)
		},
	}
	cmd.AddCommand(newIgnoreDefaultsCmd(), newIgnoreInstallCmd())
	return cmd
}

func runIgnoreStatus(ctx context.Context, w io.Writer) error {
	if ctx == nil {
		ctx = context.Background()
	}
	root := projects.GetShmemRoot()
	r, signedIn := shareclient.Remote()
	var syncErr error
	if signedIn {
		sctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		rep, err := syncIgnoreRules(sctx, true)
		cancel()
		syncErr = err
		printIgnoreMerge(rep)
	}
	files, err := ignore.ReadRuleFiles(root)
	if err != nil {
		return err
	}
	fmt.Fprintln(w, "Your .shmemignore rules:")
	if len(files) == 0 {
		fmt.Fprintln(w, "  none of your own")
	}
	for _, f := range files {
		label := "global"
		if f.Tag != "" {
			label = "project " + f.Tag
		}
		fmt.Fprintf(w, "  %-18s %s  %s\n", label, tildePath(ignore.RuleFilePath(root, f.Tag)), ruleCount(ignore.UserRules(f.Content)))
	}
	fmt.Fprintf(w, "  %-18s %s  %s (shmem ignore defaults)\n", "built in", "credential filters", ruleCount(ignore.Effective(ignore.DefaultGlobalRules)))
	fmt.Fprintln(w)

	st := ignoresync.LoadState(root)
	switch {
	case !signedIn:
		fmt.Fprintln(w, "Not signed in: these rules apply on this machine only.")
	case syncErr != nil:
		fmt.Fprintf(w, "Couldn't sync with %s: %v\n", hostOf(r.URL), syncErr)
	case st.Unsupported:
		fmt.Fprintf(w, "%s doesn't keep .shmemignore rules: they apply on this machine only.\n", hostOf(r.URL))
	default:
		fmt.Fprintf(w, "Synced with your account on %s. They filter what you share and what your connectors save there,\nand every machine you sign in on uses them.\n", hostOf(r.URL))
	}
	if signedIn && len(st.MergedTags) > 0 && time.Since(st.MergedAt) < 7*24*time.Hour {
		fmt.Fprintf(w, "Merged %s: rules from this machine and another were combined.\n", st.MergedAt.Format("Jan 2 15:04"))
	}
	return nil
}

func ruleCount(rules string) string {
	n := 0
	if rules != "" {
		n = len(strings.Split(rules, "\n"))
	}
	if n == 1 {
		return "1 rule"
	}
	return fmt.Sprintf("%d rules", n)
}

// hostOf is a server URL's host, for display.
func hostOf(raw string) string {
	if u, err := url.Parse(raw); err == nil && u.Host != "" {
		return u.Host
	}
	return raw
}

func newIgnoreDefaultsCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "defaults",
		Short: "Print shmem's built-in credential rules",
		Long: `Prints the credential filters built into shmem. They apply after your
own rules everywhere, so there's no need to copy them into a file.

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
		Short: "Write a fresh " + config.RootLabel(".shmemignore"),
		Long: `Writes ` + config.RootLabel(".shmemignore") + ` with no rules of your own, ready to edit.
The built-in credential rules apply either way.

Refuses to overwrite a file with rules of your own unless you pass
--force. An untouched copy of an older default is replaced.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			path := ignore.GlobalPath()
			if !force {
				created, _, err := ignore.EnsureGlobalDefault()
				if err != nil {
					return err
				}
				if !created {
					data, _ := os.ReadFile(path)
					if ignore.UserRules(string(data)) != "" {
						return fmt.Errorf("%s has rules of your own; pass --force to overwrite", path)
					}
					fmt.Printf("%s is ready.\n", path)
					return nil
				}
				fmt.Printf("Wrote %s.\n", path)
				return nil
			}
			if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
				return fmt.Errorf("create %s: %w", filepath.Dir(path), err)
			}
			if err := os.WriteFile(path, []byte(ignore.StubRules), 0600); err != nil {
				return fmt.Errorf("write %s: %w", path, err)
			}
			fmt.Printf("Overwrote %s.\n", path)
			return nil
		},
	}
	cmd.Flags().BoolVar(&force, "force", false, "Overwrite an existing .shmemignore")
	return cmd
}
