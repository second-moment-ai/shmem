// Package docs provides the embedded shmem documentation site.
package docs

import (
	"embed"
	"io/fs"
)

//go:embed dist
var distFS embed.FS

// FS returns the embedded docs site as an fs.FS rooted at dist/.
func FS() (fs.FS, error) {
	return fs.Sub(distFS, "dist")
}
