//go:build !darwin && !linux

package cli

import "testing"

// writeLegacyIndexBuildJob: earlier versions installed no job here, and
// fakeIndexBuildJobs skips the tests that would write one.
func writeLegacyIndexBuildJob(t *testing.T, dbPath string) {
	t.Helper()
	t.Skip("no index build job on this platform")
}
