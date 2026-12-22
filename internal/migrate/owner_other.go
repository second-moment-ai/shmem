//go:build !unix

package migrate

func sameOwner(string) error { return nil }
