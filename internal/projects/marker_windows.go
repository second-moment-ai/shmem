//go:build windows

package projects

import "os"

// plantedByOther has no cheap answer on Windows; the marker's content
// is still checked.
func plantedByOther(string, os.FileInfo) bool { return false }
