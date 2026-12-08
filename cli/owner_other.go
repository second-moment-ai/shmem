//go:build !unix

package cli

// ownedByOther reports whether the file at path belongs to another user;
// file ownership is not checked on this platform.
func ownedByOther(string) (string, bool) { return "", false }
