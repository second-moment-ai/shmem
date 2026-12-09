//go:build windows

package store

// Windows has no flock (see internal/flock). Two drains of one store are
// safe, since each takes the write lock without waiting and yields it;
// the request stamp keeps them rare.
// rankBackfillLocks reports whether lockRankBackfill excludes other
// drains; without it a drain leaves the request stamp in place.
const rankBackfillLocks = false

func lockRankBackfill(string) func() { return func() {} }

func rankBackfillRunning(string) bool { return false }
