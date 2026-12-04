package projects

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// maxMarkerBytes bounds a .shmem/project read. A project name is short;
// anything longer is not a marker.
const maxMarkerBytes = 1024

// ErrNoMarker is ReadMarker's answer for a directory with no marker.
// Any other error means a marker is there but was refused.
var ErrNoMarker = errors.New("no .shmem/project marker")

// ReadMarker reads dir/.shmem/project and returns the project it names.
//
// The file comes from whatever repo the user is working in (the docs
// tell teams to commit it), so it is untrusted. It is refused, with an
// error saying why, unless it is a regular file of at most
// maxMarkerBytes whose trimmed content is a single project tag
// (ValidTag: no path separators, not "." or ".."), and, when it sits in
// a directory other users can write (/tmp), it belongs to this user.
// The tag becomes a path component (a project's .shmemignore) and the
// project facts are filed under, so a value that could climb out of the
// projects dir, or a symlink to a device, never gets that far.
func ReadMarker(dir string) (string, error) {
	path := filepath.Join(dir, ".shmem", "project")
	// Stat, not Open, first: opening a FIFO would block. Symlinks are
	// followed, so a marker linked to a regular file still works, but a
	// link to /dev/zero is refused here.
	info, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", ErrNoMarker
	}
	if err != nil {
		return "", err
	}
	switch {
	case !info.Mode().IsRegular():
		return "", fmt.Errorf("%s is not a regular file", path)
	case info.Size() > maxMarkerBytes:
		return "", fmt.Errorf("%s is larger than %d bytes", path, maxMarkerBytes)
	case plantedByOther(dir, info):
		return "", fmt.Errorf("%s belongs to another user, in a directory other users can write", path)
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxMarkerBytes+1))
	if err != nil {
		return "", err
	}
	if len(data) > maxMarkerBytes {
		return "", fmt.Errorf("%s is larger than %d bytes", path, maxMarkerBytes)
	}
	name := strings.TrimSpace(string(data))
	if name == "" {
		return "", ErrNoMarker // an empty marker names nothing, as before
	}
	if err := ValidTag(name); err != nil {
		return "", fmt.Errorf("%s: %w", path, err)
	}
	return name, nil
}
