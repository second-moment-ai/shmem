package servermain

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// authMarker is left in a root the first time it is served with
// authentication. Without it, a missing keys file is indistinguishable
// from a server meant to run open: a keys.json that
// was deleted or moved would bring the next start up with no auth and
// every request unscoped. With the marker, that start refuses instead.
const authMarker = ".auth-required"

// checkAuthMarker records that root is served with auth, or refuses to
// serve it without auth once it has been.
func checkAuthMarker(root string, authed bool) error {
	path := filepath.Join(root, authMarker)
	if authed {
		if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
			return err // present (nil), or unreadable
		}
		// A new deployment's root may not exist yet; the server would
		// make it later. Make it now so the marker lands on the first
		// start, and stop if it can't: a marker that silently failed to
		// write would leave the next start without auth free to run open.
		if err := os.MkdirAll(root, 0700); err != nil {
			return fmt.Errorf("create root for %s: %w", authMarker, err)
		}
		if err := os.WriteFile(path, []byte("This root is served with authentication; shmem-mcp will not serve it without.\n"), 0600); err != nil {
			return fmt.Errorf("write %s: %w", path, err)
		}
		return nil
	}
	if _, err := os.Stat(path); err == nil {
		return fmt.Errorf("%s was served with authentication before, but none is configured now (is %s missing?). "+
			"Restore keys.json or the OIDC settings. To serve this root without authentication on purpose, delete %s",
			root, filepath.Join(root, "keys.json"), path)
	}
	return nil
}
