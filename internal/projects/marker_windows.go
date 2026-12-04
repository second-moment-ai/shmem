//go:build windows

package projects

import "os"

// ownedByMe has no cheap answer on Windows; the marker's content is
// still checked.
func ownedByMe(os.FileInfo) bool { return true }
