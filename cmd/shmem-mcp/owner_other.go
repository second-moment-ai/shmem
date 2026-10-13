//go:build !unix

package main

func sameOwner(string) error { return nil }
