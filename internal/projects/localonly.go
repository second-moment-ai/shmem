package projects

import (
	"encoding/json"
	"fmt"
	"github.com/second-moment-ai/shmem/internal/accountdb"
	"path/filepath"
	"sort"
	"strings"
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
func canonical(project string) string { return DisplayName(project) }

// LocalOnlyProjects returns the local-only projects, sorted. A missing
// or unreadable list is empty.
func LocalOnlyProjects() []string {
	list, _ := readLocalOnly()
	return list
}

// readLocalOnly is LocalOnlyProjects for a caller about to change the
// list: it says when the list could not be read, since saving a change
// made to an empty stand-in would drop every other project's mark and
// let those projects sync.
func readLocalOnly() ([]string, error) {
	data, ok, err := accountdb.ReadState(LocationOf(GetShmemRoot()), LocalOnlyState)
	if err != nil {
		return nil, fmt.Errorf("read the local-only list: %w", err)
	}
	if !ok {
		return nil, nil
	}
	var l localOnlyList
	if json.Unmarshal(data, &l) != nil {
		return nil, nil
	}
	sort.Strings(l.Projects)
	return l.Projects, nil
}

// LocalOnlySet is LocalOnlyProjects as a set, for checking many facts.
type LocalOnlySet map[string]bool

// unreadable marks a set whose list could not be read. No project can
// have the name (see ValidTag).
const unreadable = "\x00unreadable"

// LoadLocalOnly reads the local-only projects into a set. The set is
// what keeps a project's memory on this machine, so when the list cannot
// be read every project counts as local-only: memory held back is sent
// by a later push, and memory sent cannot be called back.
func LoadLocalOnly() LocalOnlySet {
	set := LocalOnlySet{}
	list, err := readLocalOnly()
	if err != nil {
		set[unreadable] = true
	}
	for _, p := range list {
		set[p] = true
	}
	return set
}

// Has reports whether project ("" for default) is local-only.
func (s LocalOnlySet) Has(project string) bool { return s[unreadable] || s[canonical(project)] }

// IsLocalOnly reports whether project ("" for default) is local-only
// on this machine.
func IsLocalOnly(project string) bool { return LoadLocalOnly().Has(project) }

// ValidTag checks a project tag as the local-only list takes it: any
// tag the store can hold for this account's own memory. That is wider
// than ValidateProjectName, which governs project directories: memory
// can carry a tag from a .shmem/project file or an import that no
// directory could be named. An "owner/name" ref is another account's
// space, never local-only.
func ValidTag(project string) error {
	switch {
	case project == "" || project == "." || project == "..":
		return fmt.Errorf("%w: %q isn't a project", ErrInvalidName, project)
	case strings.ContainsAny(project, "/\\\x00"):
		return fmt.Errorf("%w: %q can't be a project of yours (a / names another account's space)", ErrInvalidName, project)
	}
	return nil
}

// SetLocalOnly marks project local-only on this machine, or clears the
// mark. The list is read, changed and written under a lock, so two
// processes changing marks at once (a login answer and an unsync, say)
// don't lose one.
func SetLocalOnly(project string, on bool) error {
	project = canonical(project)
	if err := ValidTag(project); err != nil {
		return err
	}
	unlock, err := lockLocalOnly()
	if err != nil {
		return fmt.Errorf("lock the local-only list: %w", err)
	}
	defer unlock()
	list, err := readLocalOnly()
	if err != nil {
		return err
	}
	set := LocalOnlySet{}
	for _, p := range list {
		set[p] = true
	}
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
	return accountdb.WriteState(LocationOf(GetShmemRoot()), LocalOnlyState, append(data, '\n'))
}
