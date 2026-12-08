//go:build !darwin && !linux

package cli

import "errors"

// No scheduler here: indexBuildScheduler stays nil, and a deferred build
// waits for the user, whom the hooks remind daily.

func indexBuildJobFiles() []string { return nil }

func indexBuildEnvEntry(k, v string) string { return k + "=" + v }

func installIndexBuildJob(string) error {
	return errors.New("no scheduler on this platform")
}

func removeIndexBuildJob() error { return nil }
