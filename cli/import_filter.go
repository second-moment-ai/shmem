package cli

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/second-moment-ai/shmem/internal/scope"
)

// importFilter narrows an import of agent history to the sessions that
// ran in some folders: the one --dir names, and in scoped mode the ones
// on the machine's project list.
type importFilter struct {
	dir    string      // --dir, as scope.ProjectFolder gives it; "" for none
	scoped scope.State // this machine's mode and list
}

// importScope is the filter the running import applies. The import
// command sets it before an importer runs; the importers read it.
var importScope importFilter

// folderImportHints are the importers whose sessions record the folder
// they ran in, and so can be filtered by one.
var folderImportHints = map[string]bool{
	"shmem import --from claude-code": true,
	"shmem import --from cursor":      true,
	"shmem import --from codex-cli":   true,
	"shmem import --from copilot-cli": true,
	"shmem import --from cline":       true,
	"shmem import --from opencode":    true,
}

// newImportFilter builds the filter for --dir (which may be "") on this
// machine. In scoped mode --dir has to name a folder on the list.
func newImportFilter(dir string) (importFilter, error) {
	f := importFilter{scoped: scope.Load()}
	if f.scoped.Scoped && f.scoped.Err != nil {
		return f, fmt.Errorf("shmem is in scoped mode and its project list can't be used: %v", f.scoped.Err)
	}
	if dir == "" {
		return f, nil
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return f, fmt.Errorf("--dir %s: %w", dir, err)
	}
	if info, err := os.Stat(abs); err != nil || !info.IsDir() {
		return f, fmt.Errorf("--dir %s is not a folder", dir)
	}
	f.dir = scope.ProjectFolder(abs)
	if f.scoped.Scoped {
		if _, ok := f.scoped.Match(f.dir); !ok {
			return f, fmt.Errorf("shmem is in scoped mode and %s isn't in a project on its list. To add it: shmem init, in that folder", tildePath(f.dir))
		}
	}
	return f, nil
}

func (f importFilter) active() bool { return f.dir != "" || f.scoped.Scoped }

// take reports whether a session that ran in sessionDir is imported,
// and the project the scoped-mode list names for it ("" otherwise: the
// importer picks one as usual). A session with no recorded folder is
// left out of a filtered import.
func (f importFilter) take(sessionDir string) (project string, ok bool) {
	if !f.active() {
		return "", true
	}
	// A folder that isn't an absolute path on this machine says nothing
	// about where the session ran: Cursor records a remote window's (SSH,
	// WSL, a dev container) as a vscode-remote:// URI, which would
	// otherwise resolve to somewhere under the working directory.
	if sessionDir == "" || !filepath.IsAbs(sessionDir) {
		return "", false
	}
	if f.dir != "" && !scope.Inside(sessionDir, f.dir) {
		return "", false
	}
	if f.scoped.Scoped {
		return f.scoped.Match(sessionDir)
	}
	return "", true
}

// project is the project a taken session goes to: --project when given,
// then the scoped-mode list's, then the importer's own choice.
func importProject(target, listed string, fallback func() string) string {
	if target != "" {
		return target
	}
	if listed != "" {
		return listed
	}
	return fallback()
}

// scopedImportTarget is the project an import with no folder of its own
// (files, a ChatGPT export, GitHub) writes to. Outside scoped mode that
// is target unchanged. In scoped mode it has to be a project on the
// list: target when given, else the one the working directory is in.
func scopedImportTarget(target string) (string, error) {
	sc := scope.Load()
	if !sc.Scoped {
		return target, nil
	}
	if sc.Err != nil {
		return "", fmt.Errorf("shmem is in scoped mode and its project list can't be used: %v", sc.Err)
	}
	if target != "" {
		if !sc.Has(target) {
			return "", fmt.Errorf("shmem is in scoped mode and %q isn't a project on its list. To add one: shmem init, in its folder", target)
		}
		return target, nil
	}
	cwd, _ := os.Getwd()
	name, ok := sc.Match(cwd)
	if !ok {
		return "", fmt.Errorf("shmem is in scoped mode and this folder isn't in a project on its list. Name one with --project, or run shmem init here")
	}
	return name, nil
}
