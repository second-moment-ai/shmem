package projects

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"unicode"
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
// error saying why, unless it is a regular file, not a symlink, in a
// .shmem directory that is not a symlink either, of at most
// maxMarkerBytes whose trimmed content is a single line naming a
// project tag (ValidTag: no path separators, not "." or "..", and here
// no control characters), and, when it sits in a directory other users
// can write (/tmp), it belongs to this user.
//
// The tag becomes a path component (a project's .shmemignore), is
// stored with every fact captured in the repo, and syncs to the user's
// server, without the redaction fact content gets. A symlink would let
// a repo name any file the user can read (git stores symlinks, so a
// cloned repo can point .shmem/project at ~/.config/sops/age/keys.txt)
// and have its content copied into the store as a project name. So the
// marker's content is only ever the repo's own.
func ReadMarker(dir string) (string, error) {
	shmemDir := filepath.Join(dir, ".shmem")
	path := filepath.Join(shmemDir, "project")
	// Lstat, not Open, first: opening a FIFO would block, and a symlink
	// must be seen as one, not followed.
	di, err := os.Lstat(shmemDir)
	if errors.Is(err, fs.ErrNotExist) {
		return "", ErrNoMarker
	}
	if err != nil {
		return "", err
	}
	if di.Mode()&fs.ModeSymlink != 0 {
		return "", fmt.Errorf("%s is a symlink; a project marker must be the repo's own file", shmemDir)
	}
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", ErrNoMarker
	}
	if err != nil {
		return "", err
	}
	switch {
	case info.Mode()&fs.ModeSymlink != 0:
		return "", fmt.Errorf("%s is a symlink; a project marker must be the repo's own file", path)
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
	// The path was checked, then opened: make sure the file opened is the
	// one checked, not a symlink swapped in between.
	if fi, err := f.Stat(); err != nil || !os.SameFile(fi, info) {
		return "", fmt.Errorf("%s changed while it was read", path)
	}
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
	if strings.IndexFunc(name, unicode.IsControl) >= 0 {
		return "", fmt.Errorf("%s: %w: a project marker is one line, with no control characters", path, ErrInvalidName)
	}
	if err := ValidTag(name); err != nil {
		return "", fmt.Errorf("%s: %w", path, err)
	}
	return name, nil
}
