package mcpserver

import (
	"path/filepath"

	"github.com/second-moment-ai/shmem/internal/projects"
)

// projectDir is the config dir of the named project under root. Every
// tool that turns a caller-supplied project name into a path goes
// through here: the name must be a plain project name, which keeps the
// result inside root's projects dir.
func projectDir(root, name string) (string, error) {
	if err := projects.ValidateProjectName(name); err != nil {
		return "", err
	}
	return filepath.Join(root, "projects", name), nil
}
