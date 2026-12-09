//go:build !darwin && !linux

package cli

import "errors"

// No scheduler here: indexBuildScheduler stays nil, and there is no job
// to remove.

func indexBuildJobFiles() []string { return nil }

func indexBuildEnvEntry(k, v string) string { return k + "=" + v }

func installIndexBuildJob(string) error {
	return errors.New("no scheduler on this platform")
}

func removeIndexBuildJob() error { return nil }
