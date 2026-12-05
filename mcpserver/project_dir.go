package mcpserver

import (
	"fmt"
	"path/filepath"

	"github.com/second-moment-ai/shmem/internal/ignore"
	"github.com/second-moment-ai/shmem/internal/projects"
)

// projectDir is the config dir of the named project under root, for a
// tool that creates something new there (a share): the name must be a
// plain project name, as create_project requires.
func projectDir(root, name string) (string, error) {
	if err := projects.ValidateProjectName(name); err != nil {
		return "", err
	}
	return filepath.Join(root, "projects", name), nil
}

// existingProjectDir is the config dir of a project tag that may
// already have one. Config dirs predate the strict name rule, and
// set_ignore_rules still makes them for any tag ignore.ValidTag allows
// (My_App, foo.bar), so those names work here too. ValidTag keeps the
// name a single path component that cannot climb out of root's
// projects dir.
func existingProjectDir(root, name string) (string, error) {
	if !isProjectTag(name) {
		return "", fmt.Errorf("%w: %q is not a project name", projects.ErrInvalidName, name)
	}
	return filepath.Join(root, "projects", name), nil
}

// isProjectTag reports whether name can be a project's tag and config
// dir name: non-empty and one safe path component.
func isProjectTag(name string) bool {
	return name != "" && ignore.ValidTag(name)
}
