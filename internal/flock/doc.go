// Package flock is the shared cross-process lock on Unix: an exclusive
// flock(2) on a lock file, released by closing it. flock is per open
// file description, so two goroutines in one process exclude each other
// as well as two processes do.
//
// Windows has no implementation here. Each caller keeps its own
// process-level mutex fallback in a flock_windows.go of its own, since
// those fallbacks differ in scope (one mutex per package, or per lock
// name) and the production deployment is not Windows.
package flock
