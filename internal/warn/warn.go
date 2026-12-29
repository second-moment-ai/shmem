// Package warn is the user-facing-warning channel for shmem internals.
//
// Background: through v0.2.0–v0.2.4 the project had a "best-effort" design
// where misconfigured state would be silently papered over (ollama default
// when keys weren't configured, caller-metadata filters silently activated,
// pull timeouts swallowed, etc.). The user typically only noticed when
// answer quality degraded — usually after an expensive debugging session.
// This package is the loud-rather-than-silent replacement: when shmem
// detects a state that previously would have been quietly worked around,
// the relevant code path calls Warnf to surface it on stderr.
//
// Output shape:   shmem: warning [<category>]: <msg>
//
// Suppression:    SHMEM_QUIET=1 in the environment silences everything
//
//	(opt-out, not opt-in — defaults are loud).
//
// Dedup:          first occurrence of each (category, msg) pair fires;
//
//	subsequent identical warnings within the same process
//	are dropped. Keeps hot paths from spamming stderr.
package warn

import (
	"fmt"
	"io"
	"os"
	"sync"
)

var (
	mu     sync.Mutex
	seen             = make(map[string]struct{})
	writer io.Writer = os.Stderr // overridable for tests
)

// Warnf emits a warning to stderr in the form
//
//	shmem: warning [<category>]: <msg>
//
// where msg is fmt.Sprintf(format, args...). Returns immediately when
// SHMEM_QUIET is set. Each unique (category, msg) pair fires at most
// once per process.
//
// Categories are short kebab-case strings: "provider", "retrieval",
// "sync", "config". Keep them stable — they're effectively a public
// taxonomy users will grep on.
func Warnf(category, format string, args ...any) {
	if os.Getenv("SHMEM_QUIET") != "" {
		return
	}
	msg := fmt.Sprintf(format, args...)
	key := category + "\x00" + msg

	mu.Lock()
	if _, ok := seen[key]; ok {
		mu.Unlock()
		return
	}
	seen[key] = struct{}{}
	mu.Unlock()

	fmt.Fprintf(writer, "shmem: warning [%s]: %s\n", category, msg)
}

// Repeatf is Warnf without the dedup: it prints even when the same
// warning printed before, and records it as printed. For callers that
// decide on their own when a warning is new, such as the start of each
// outage of a service. SHMEM_QUIET still silences it.
func Repeatf(category, format string, args ...any) {
	if os.Getenv("SHMEM_QUIET") != "" {
		return
	}
	msg := fmt.Sprintf(format, args...)
	mu.Lock()
	seen[category+"\x00"+msg] = struct{}{}
	mu.Unlock()
	fmt.Fprintf(writer, "shmem: warning [%s]: %s\n", category, msg)
}

// MarkSeen records a warning as printed without printing it, for a caller
// that reported the same message another way (a server's log line), so a
// later Warnf with it stays quiet.
func MarkSeen(category, format string, args ...any) {
	mu.Lock()
	seen[category+"\x00"+fmt.Sprintf(format, args...)] = struct{}{}
	mu.Unlock()
}

// Reset clears the dedup cache. Test-only.
func Reset() {
	mu.Lock()
	seen = make(map[string]struct{})
	mu.Unlock()
}

// SetOutput redirects warning output. Test-only.
func SetOutput(w io.Writer) {
	mu.Lock()
	writer = w
	mu.Unlock()
}
