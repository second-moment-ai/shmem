package cli

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

// helpText is what --help shows of a command's own: its descriptions,
// examples and flag descriptions.
func helpText(c *cobra.Command) string {
	return strings.Join([]string{c.Short, c.Long, c.Example, c.LocalFlags().FlagUsages()}, "\n")
}

// eachCommand calls fn for root and every command under it.
func eachCommand(root *cobra.Command, fn func(*cobra.Command)) {
	fn(root)
	for _, c := range root.Commands() {
		eachCommand(c, fn)
	}
}

// Help text names the files of the active root, as status and
// `config show` do: ~/.shmem/... under the default root, the real path
// under SHMEM_ROOT. It used to say ~/.shmem whatever the root, so
// `shmem remote --help` in a sandbox pointed at the default root's
// remotes.json.
func TestHelpNamesActiveRoot(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	// The files each command's help names, as paths under the root.
	named := map[string][][]string{
		"shmem remote":               {{"remotes.json"}},
		"shmem ignore":               {{".shmemignore"}, {"projects", "<tag>", ".shmemignore"}},
		"shmem ignore install":       {{".shmemignore"}},
		"shmem admin project create": {{"projects", "<name>"}, {"db"}},
		"shmem admin project delete": {{"projects", "<name>"}},
		"shmem admin project rename": {{"projects", "OLD"}, {"projects", "NEW"}},
		"shmem import":               {{"muse", "pending.json"}, {"muse", "watermark.json"}},
	}
	check := func(t *testing.T, rootLabel string) {
		t.Helper()
		seen := map[string]bool{}
		eachCommand(NewRootCmd("test"), func(c *cobra.Command) {
			files, ok := named[c.CommandPath()]
			if !ok {
				return
			}
			seen[c.CommandPath()] = true
			help := helpText(c)
			for _, elem := range files {
				want := filepath.Join(append([]string{rootLabel}, elem...)...)
				if !strings.Contains(help, want) {
					t.Errorf("%s: help should name %s:\n%s", c.CommandPath(), want, help)
				}
			}
		})
		for path := range named {
			if !seen[path] {
				t.Errorf("no command %q", path)
			}
		}
	}

	t.Run("default root", func(t *testing.T) {
		t.Setenv("SHMEM_ROOT", "")
		check(t, filepath.Join("~", ".shmem"))
	})

	t.Run("another root", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "sandbox")
		t.Setenv("SHMEM_ROOT", root)
		check(t, root)

		// No command's help places a file in ~/.shmem under another
		// root. Install's names it as the default, beside SHMEM_ROOT.
		asDefault := strings.NewReplacer("~/.shmem, or $SHMEM_ROOT", "")
		eachCommand(NewRootCmd("test"), func(c *cobra.Command) {
			if help := asDefault.Replace(helpText(c)); strings.Contains(help, "~/.shmem") {
				t.Errorf("%s: help names ~/.shmem under SHMEM_ROOT=%s; build the path with config.RootLabel:\n%s",
					c.CommandPath(), root, help)
			}
		})
	})
}
