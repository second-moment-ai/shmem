package projects

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
)

// Local-only projects are this machine's own: their memory stays here
// and never syncs. `shmem admin project unsync` marks a project local-only,
// after taking it off the account; `shmem admin project sync` clears the
// mark. The mark is per machine, in <root>/local-only.json, and the
// sync layer reads it:
//
//   - writes in a local-only project don't enter the push queue;
//   - full uploads (push --all, push --stranded, a first sign-in's
//     upload) leave its facts out unless it is named;
//   - delete and unsync events pulled from the account don't remove
//     this machine's copies of its facts: they are the account letting
//     go of memory this machine keeps.
//
// The default project is named "default" here, as everywhere a project
// is named; a fact in it carries "".

// localOnlyFile is the file name of the local-only list.
const localOnlyFile = "local-only.json"

type localOnlyList struct {
	Projects []string `json:"projects"`
}

func localOnlyPath() string { return filepath.Join(GetShmemRoot(), localOnlyFile) }

// canonical names a project as the local-only list does.
func canonical(project string) string {
	if project == "" {
		return DefaultProject
	}
	return project
}

// LocalOnlyProjects returns the local-only projects, sorted. A missing
// or unreadable list is empty.
func LocalOnlyProjects() []string {
	data, err := os.ReadFile(localOnlyPath())
	if err != nil {
		return nil
	}
	var l localOnlyList
	if json.Unmarshal(data, &l) != nil {
		return nil
	}
	sort.Strings(l.Projects)
	return l.Projects
}

// LocalOnlySet is LocalOnlyProjects as a set, for checking many facts.
type LocalOnlySet map[string]bool

// LoadLocalOnly reads the local-only projects into a set.
func LoadLocalOnly() LocalOnlySet {
	set := LocalOnlySet{}
	for _, p := range LocalOnlyProjects() {
		set[p] = true
	}
	return set
}

// Has reports whether project ("" for default) is local-only.
func (s LocalOnlySet) Has(project string) bool { return s[canonical(project)] }

// IsLocalOnly reports whether project ("" for default) is local-only
// on this machine.
func IsLocalOnly(project string) bool { return LoadLocalOnly().Has(project) }

// SetLocalOnly marks project local-only on this machine, or clears the
// mark.
func SetLocalOnly(project string, on bool) error {
	project = canonical(project)
	if err := ValidateProjectName(project); err != nil && project != DefaultProject {
		return err
	}
	set := LoadLocalOnly()
	if set[project] == on {
		return nil
	}
	if on {
		set[project] = true
	} else {
		delete(set, project)
	}
	l := localOnlyList{Projects: []string{}}
	for p := range set {
		l.Projects = append(l.Projects, p)
	}
	sort.Strings(l.Projects)
	data, err := json.MarshalIndent(l, "", "  ")
	if err != nil {
		return err
	}
	path := localOnlyPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(data, '\n'), 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return errors.Join(err, os.Remove(tmp))
	}
	return nil
}
