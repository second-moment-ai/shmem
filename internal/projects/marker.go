package projects

import (
	"io"
	"os"
	"path/filepath"
	"strings"
)

// maxMarkerBytes bounds a .shmem/project read. A project name is short;
// anything longer is not a marker.
const maxMarkerBytes = 1024

// ReadMarker reads dir/.shmem/project and returns the project it names.
//
// The file comes from whatever repo the user is working in (the docs
// tell teams to commit it), so it is untrusted: ok is false unless it is
// a regular file of at most maxMarkerBytes, owned by this user where
// ownership is known, whose trimmed content is a single project tag
// (ValidTag: no path separators, not "." or ".."). The tag becomes a
// path component (a project's .shmemignore) and the project facts are
// filed under, so a value that could climb out of the projects dir, or
// a symlink to a device, never gets that far.
func ReadMarker(dir string) (name string, ok bool) {
	path := filepath.Join(dir, ".shmem", "project")
	// Stat, not Open, first: opening a FIFO would block. Symlinks are
	// followed, so a marker linked to a regular file still works, but a
	// link to /dev/zero is refused here.
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxMarkerBytes || !ownedByMe(info) {
		return "", false
	}
	f, err := os.Open(path)
	if err != nil {
		return "", false
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxMarkerBytes+1))
	if err != nil || len(data) > maxMarkerBytes {
		return "", false
	}
	name = strings.TrimSpace(string(data))
	if ValidTag(name) != nil {
		return "", false
	}
	return name, true
}
