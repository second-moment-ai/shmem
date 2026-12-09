//go:build !darwin && !linux

package indexjobtest

// legacyFiles is none: earlier versions installed no job here.
func legacyFiles(string) []string { return nil }
