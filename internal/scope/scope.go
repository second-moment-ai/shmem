// Package scope is scoped mode: a machine in it captures, imports and
// syncs nothing outside the projects on its list.
//
// The list is <root>/scope.json, written by `shmem init`. It names each
// project and its folders, with folders under the home directory stored
// relative to it, so the file can be copied to another machine. A list
// that says "projects" puts a machine in scoped mode by being there.
//
// The machine also records the mode itself, in <root>/scope-mode. Once
// it has, a list that is missing or unreadable means nothing is in
// scope: a lost file must not turn capture back on everywhere.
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

func machineScoped() bool {
	data, err := os.ReadFile(modePath())
	return err == nil && strings.TrimSpace(string(data)) == scopeProjects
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

// Load reads the mode and the list.
func Load() State {
	machine := machineScoped()
	l, err := readList()
	switch {
	case err == nil && l.Scope == scopeProjects:
		if !machine {
			// A list brought from another machine: remember the mode
			// here, so losing the list later fails closed.
			_ = writeMode()
		}
		return State{Scoped: true, Projects: l.Projects}
	case !machine:
		return State{}
	case err == nil:
		return State{Scoped: true, Err: fmt.Errorf("%s does not say \"scope\": \"projects\"", listPath())}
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
	name, depth := "", -1
	for _, p := range s.Projects {
		for _, f := range p.Folders {
			folder := resolve(expand(f))
			for _, c := range candidates {
				if within(c, folder) && len(folder) > depth {
					name, depth = p.Name, len(folder)
				}
			}
		}
	}
	return name, depth >= 0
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
		if within(c, folder) {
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
	return writeMode()
}

// Disable takes this machine out of scoped mode. The list keeps its
// projects.
func Disable() error {
	unlock, err := lock()
	if err != nil {
		return err
	}
	defer unlock()
	if l, err := readList(); err == nil && l.Scope == scopeProjects {
		l.Scope = scopeEverywhere
		if err := writeList(l); err != nil {
			return err
		}
	}
	if err := os.Remove(modePath()); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// Add lists folder under project.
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
		l = list{Scope: scopeProjects}
	case err != nil:
		return fmt.Errorf("not replacing a list that can't be read: %w", err)
	}
	folder = portable(folder)
	found := false
	for i := range l.Projects {
		if l.Projects[i].Name != project {
			continue
		}
		found = true
		for _, f := range l.Projects[i].Folders {
			if f == folder {
				return nil
			}
		}
		l.Projects[i].Folders = append(l.Projects[i].Folders, folder)
	}
	if !found {
		l.Projects = append(l.Projects, Project{Name: project, Folders: []string{folder}})
	}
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

func writeMode() error {
	if err := os.MkdirAll(filepath.Dir(modePath()), 0o700); err != nil {
		return err
	}
	return os.WriteFile(modePath(), []byte(scopeProjects+"\n"), 0o600)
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
