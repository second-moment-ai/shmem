//go:build !windows

package cli

import "os"

// enableVT reports whether f's terminal interprets ANSI escape codes. Unix
// terminals do.
func enableVT(*os.File) bool { return true }
