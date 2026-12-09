//go:build !darwin && !linux

package indexjob

// No scheduler here: an earlier version installed no job, and there is
// none to remove.

// Files is none.
func Files() []string { return nil }

// EnvEntry is k=v; no job file holds it.
func EnvEntry(k, v string) string { return k + "=" + v }

func removeJob() error { return nil }
