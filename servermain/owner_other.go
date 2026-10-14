//go:build !unix

package servermain

func sameOwner(string) error { return nil }
