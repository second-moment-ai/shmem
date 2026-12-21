// Package scope is scoped mode: a machine in it captures, imports and
// syncs nothing outside the projects on its list.
//
// The list is <root>/scope.json, written by `shmem init`. It names each
// project and its folders, with folders under the home directory stored
// relative to it, so the file can be copied to another machine or
// shared between machines. A list puts a machine in scoped mode by
// being there, unless that machine was taken out of it.
//
// The machine records its own mode in <root>/scope-mode, which is never
// shared. Once it says scoped, a list that is missing or unreadable
// means nothing is in scope: a lost file must not turn capture back on
// everywhere. Once it says everywhere, a list that is still there (one
// shared with a machine that stays scoped) doesn't turn scoped mode
// back on.
package scope

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/second-moment-ai/shmem/internal/projects"
)

const (
	listFile = "scope.json"
	modeFile = "scope-mode"

	scopeProjects   = "projects"
	scopeEverywhere = "everywhere"
)

// Project is one entry of the list.
type Project struct {
	Name    string   `json:"name"`
	Folders []string `json:"folders"`
}

type list struct {
	Scope    string    `json:"scope"`
	Projects []Project `json:"projects"`
}

// State is this machine's mode and list.
type State struct {
	// Scoped is whether the machine is in scoped mode.
	Scoped bool
	// Projects is the list. Empty when Err is set.
	Projects []Project
	// Err says why a scoped machine has no usable list. Nothing is in
	// scope while it is set.
	Err error
}

func listPath() string { return filepath.Join(projects.GetShmemRoot(), listFile) }
func modePath() string { return filepath.Join(projects.GetShmemRoot(), modeFile) }

// ListPath is where the list is kept.
func ListPath() string { return listPath() }

// machineMode is the mode this machine was put in: scopeProjects,
// scopeEverywhere, or "" when nobody has chosen. It is kept apart from
// the list, which may be shared between machines.
func machineMode() string {
	data, err := os.ReadFile(modePath())
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

func readList() (list, error) {
	var l list
	data, err := os.ReadFile(listPath())
	if err != nil {
		return l, err
	}
	if err := json.Unmarshal(data, &l); err != nil {
		return l, fmt.Errorf("%s: %w", listPath(), err)
	}
	return l, nil
}

// Load reads the mode and the list. The machine's own mode decides: a
// machine put in scoped mode stays in it whatever the list says or
// whether it can be read, and one taken out of it stays out though a
// shared list is still there. A machine nobody has chosen for is
// scoped when it has a list, one brought from another machine.
func Load() State {
	mode := machineMode()
	if mode == scopeEverywhere {
		return State{}
	}
	l, err := readList()
	if mode != scopeProjects {
		if err != nil || l.Scope != scopeProjects {
			return State{}
		}
		// Remember the mode here, so losing the list later fails closed.
		_ = writeMode(scopeProjects)
		return State{Scoped: true, Projects: l.Projects}
	}
	switch {
	case err == nil:
		return State{Scoped: true, Projects: l.Projects}
	case errors.Is(err, fs.ErrNotExist):
		return State{Scoped: true, Err: fmt.Errorf("%s is missing", listPath())}
	}
	return State{Scoped: true, Err: err}
}

// Match reports whether dir is in scope, and the project it belongs to:
// the one whose listed folder holds dir, the deepest when folders nest.
// A git worktree counts as the same path in its main checkout.
func (s State) Match(dir string) (string, bool) {
	if !s.Scoped || s.Err != nil || dir == "" {
		return "", false
	}
	candidates := candidatePaths(dir)
	name, nearest := "", -1
	for _, p := range s.Projects {
		for _, f := range p.Folders {
			folder := resolve(expand(f))
			for _, c := range candidates {
				if n := stepsUp(c, folder); n >= 0 && (nearest < 0 || n < nearest) {
					name, nearest = p.Name, n
				}
			}
		}
	}
	return name, nearest >= 0
}

// stepsUp is how many folders above path dir is: 0 when they are the
// same folder, -1 when path isn't in dir. Spelling is compared first,
// which also works for a path that no longer exists. Then the folders
// themselves are, since one folder can be reached by more than one
// spelling: on a disk that ignores case, the default on macOS, an agent
// may report ~/work/api for what was listed as ~/Work/api.
func stepsUp(path, dir string) int {
	sep := string(filepath.Separator)
	if path == dir {
		return 0
	}
	if within(path, dir) {
		return strings.Count(strings.TrimPrefix(path, strings.TrimSuffix(dir, sep)+sep), sep) + 1
	}
	want, err := os.Stat(dir)
	if err != nil {
		return -1
	}
	for n, p := 0, path; ; n++ {
		if info, err := os.Stat(p); err == nil && os.SameFile(info, want) {
			return n
		}
		parent := filepath.Dir(p)
		if parent == p {
			return -1
		}
		p = parent
	}
}

// candidatePaths is dir as it is matched against a folder: itself, and
// the same path in the main checkout when dir is in a git worktree.
func candidatePaths(dir string) []string {
	paths := []string{resolve(dir)}
	if main := mainCheckoutPath(paths[0]); main != "" {
		paths = append(paths, main)
	}
	return paths
}

// Inside reports whether dir is folder or inside it, a git worktree
// counting as the same path in its main checkout.
func Inside(dir, folder string) bool {
	if dir == "" || folder == "" {
		return false
	}
	folder = resolve(folder)
	for _, c := range candidatePaths(dir) {
		if stepsUp(c, folder) >= 0 {
			return true
		}
	}
	return false
}

// Has reports whether project is on the list.
func (s State) Has(project string) bool {
	if !s.Scoped || s.Err != nil {
		return false
	}
	for _, p := range s.Projects {
		if p.Name == project {
			return true
		}
	}
	return false
}

// within reports whether path is dir or inside it.
func within(path, dir string) bool {
	if path == dir {
		return true
	}
	return strings.HasPrefix(path, strings.TrimSuffix(dir, string(filepath.Separator))+string(filepath.Separator))
}

// resolve makes path absolute and follows its symlinks, as far as it
// exists.
func resolve(path string) string {
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	if real, err := filepath.EvalSymlinks(path); err == nil {
		return real
	}
	return filepath.Clean(path)
}

// expand turns a stored folder into a path on this machine.
func expand(folder string) string {
	if folder == "~" || strings.HasPrefix(folder, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, filepath.FromSlash(strings.TrimPrefix(folder, "~")))
		}
	}
	return filepath.FromSlash(folder)
}

// portable is how a folder is stored: relative to home when under it.
func portable(folder string) string {
	folder = resolve(folder)
	if home, err := os.UserHomeDir(); err == nil {
		home = resolve(home)
		if folder == home {
			return "~"
		}
		if within(folder, home) {
			return "~/" + filepath.ToSlash(strings.TrimPrefix(folder, home+string(filepath.Separator)))
		}
	}
	return folder
}

// mainCheckoutPath maps dir, inside a git worktree, to the same path in
// the worktree's main checkout. It is "" anywhere else, including in a
// submodule, whose .git is also a file but names no common directory.
func mainCheckoutPath(dir string) string {
	for top := dir; ; {
		gitPath := filepath.Join(top, ".git")
		if info, err := os.Lstat(gitPath); err == nil {
			if info.IsDir() {
				return ""
			}
			main := worktreeMain(top, gitPath)
			if main == "" {
				return ""
			}
			rel, err := filepath.Rel(top, dir)
			if err != nil {
				return ""
			}
			return resolve(filepath.Join(main, rel))
		}
		parent := filepath.Dir(top)
		if parent == top {
			return ""
		}
		top = parent
	}
}

// worktreeMain is the main checkout of the worktree at top, read from
// its .git file and the commondir file git keeps for a worktree.
func worktreeMain(top, gitPath string) string {
	data, err := os.ReadFile(gitPath)
	if err != nil {
		return ""
	}
	gitDir, ok := strings.CutPrefix(strings.TrimSpace(string(data)), "gitdir: ")
	if !ok {
		return ""
	}
	if !filepath.IsAbs(gitDir) {
		gitDir = filepath.Join(top, gitDir)
	}
	common, err := os.ReadFile(filepath.Join(gitDir, "commondir"))
	if err != nil {
		return ""
	}
	commonDir := strings.TrimSpace(string(common))
	if !filepath.IsAbs(commonDir) {
		commonDir = filepath.Join(gitDir, commonDir)
	}
	commonDir = filepath.Clean(commonDir)
	if filepath.Base(commonDir) != ".git" {
		return "" // a bare repository has no main checkout
	}
	return filepath.Dir(commonDir)
}

// ProjectFolder is the folder `shmem init` lists for dir: dir itself,
// or the same path in the main checkout when dir is in a worktree.
func ProjectFolder(dir string) string {
	dir = resolve(dir)
	if main := mainCheckoutPath(dir); main != "" {
		return main
	}
	return dir
}

// Enable puts this machine in scoped mode, creating an empty list when
// there is none.
func Enable() error {
	unlock, err := lock()
	if err != nil {
		return err
	}
	defer unlock()
	l, err := readList()
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("not replacing a list that can't be read: %w", err)
	}
	if l.Scope != scopeProjects || errors.Is(err, fs.ErrNotExist) {
		l.Scope = scopeProjects
		if err := writeList(l); err != nil {
			return err
		}
	}
	return writeMode(scopeProjects)
}

// Disable takes this machine out of scoped mode. Only this machine's
// mode changes: the list is left as it is, so another machine sharing
// it (through a dotfiles repository, say) stays scoped.
func Disable() error {
	unlock, err := lock()
	if err != nil {
		return err
	}
	defer unlock()
	return writeMode(scopeEverywhere)
}

// Add lists folder under project, and under no other: a folder belongs
// to one project, so listing it again under a new name moves it. A
// project left with no folder leaves the list.
func Add(project, folder string) error {
	if err := projects.ValidTag(project); err != nil {
		return err
	}
	unlock, err := lock()
	if err != nil {
		return err
	}
	defer unlock()
	l, err := readList()
	switch {
	case errors.Is(err, fs.ErrNotExist):
		l = list{}
	case err != nil:
		return fmt.Errorf("not replacing a list that can't be read: %w", err)
	}
	l.Scope = scopeProjects
	folder = portable(folder)
	kept := l.Projects[:0:0]
	found := false
	for _, p := range l.Projects {
		folders := p.Folders[:0:0]
		for _, f := range p.Folders {
			if f != folder {
				folders = append(folders, f)
			}
		}
		if p.Name == project {
			found = true
			folders = append(folders, folder)
		}
		if len(folders) > 0 {
			p.Folders = folders
			kept = append(kept, p)
		}
	}
	if !found {
		kept = append(kept, Project{Name: project, Folders: []string{folder}})
	}
	l.Projects = kept
	return writeList(l)
}

// Remove takes project off the list, reporting whether it was there.
func Remove(project string) (bool, error) {
	unlock, err := lock()
	if err != nil {
		return false, err
	}
	defer unlock()
	l, err := readList()
	if err != nil {
		return false, err
	}
	kept := l.Projects[:0]
	for _, p := range l.Projects {
		if p.Name != project {
			kept = append(kept, p)
		}
	}
	if len(kept) == len(l.Projects) {
		return false, nil
	}
	l.Projects = kept
	return true, writeList(l)
}

func writeMode(mode string) error {
	if err := os.MkdirAll(filepath.Dir(modePath()), 0o700); err != nil {
		return err
	}
	return os.WriteFile(modePath(), []byte(mode+"\n"), 0o600)
}

// writeList writes the list sorted, with nothing that differs between
// machines, so it diffs cleanly in a dotfiles repository. A list that
// is a symlink is written through, not replaced.
func writeList(l list) error {
	if l.Projects == nil {
		l.Projects = []Project{}
	}
	sort.Slice(l.Projects, func(i, j int) bool { return l.Projects[i].Name < l.Projects[j].Name })
	for i := range l.Projects {
		sort.Strings(l.Projects[i].Folders)
	}
	data, err := json.MarshalIndent(l, "", "  ")
	if err != nil {
		return err
	}
	path := listPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	if real, err := filepath.EvalSymlinks(path); err == nil {
		path = real
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+listFile+".*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(append(data, '\n')); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp.Name(), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
