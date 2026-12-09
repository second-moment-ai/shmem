//go:build !darwin && !linux

package cli

// No scheduler here: an earlier version installed no job, and there is
// none to remove.

func indexBuildJobFiles() []string { return nil }

func indexBuildEnvEntry(k, v string) string { return k + "=" + v }

func removeIndexBuildJob() error { return nil }
