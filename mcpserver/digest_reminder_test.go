package mcpserver

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/agentnote"
)

func resetDigestSessions() {
	digestSessions.Lock()
	digestSessions.m = map[string]*digestSession{}
	digestSessions.lastPrune = time.Time{}
	digestSessions.Unlock()
}

func TestDigestReminder(t *testing.T) {
	resetDigestSessions()
	t.Cleanup(resetDigestSessions)
	if digestReminder(nil, true) != "" {
		t.Fatal("reminder in a session's first minutes")
	}
	withDigestSession(digestSessionKey(nil), time.Now(), func(s *digestSession) { s.firstSeen = time.Now().Add(-time.Hour) })
	if digestReminder(nil, false) != "" {
		t.Error("reminder on a local server")
	}
	t.Setenv("SHMEM_DIGEST_REMINDER", "off")
	if digestReminder(nil, true) != "" {
		t.Error("reminder with SHMEM_DIGEST_REMINDER=off")
	}
	t.Setenv("SHMEM_DIGEST_REMINDER", "")
	got := withDigestReminder("answer", nil, true)
	if got != agentnote.Append("answer", agentnote.DigestReminder) {
		t.Fatalf("no reminder after an hour without a digest: %q", got)
	}
	// Capture hooks strip it, so it never lands in a stored read fact.
	if agentnote.Strip(got) != "answer" {
		t.Errorf("Strip left the reminder: %q", agentnote.Strip(got))
	}
	if digestReminder(nil, true) != "" {
		t.Error("reminder repeated at once")
	}
	withDigestSession(digestSessionKey(nil), time.Now(), func(s *digestSession) { s.reminded = time.Time{} })
	noteDigest(nil)
	if digestReminder(nil, true) != "" {
		t.Error("reminder right after a digest")
	}
}

// Some clients show only the start of a description, so the instruction
// to call session_digest must come first and be short.
func TestSessionDigestDescriptionLeadsWithDirective(t *testing.T) {
	if !strings.HasPrefix(sessionDigestDescription, sessionDigestDirective) {
		t.Fatal("session_digest description does not lead with the directive")
	}
	if n := len(strings.TrimSpace(sessionDigestDirective)); n > 70 {
		t.Errorf("directive is %d characters; keep it under 70 so it survives truncation", n)
	}
}

// The session map stays at its cap: when it is full and nothing is idle
// long enough to prune, a new session goes untracked instead of growing
// the map, and pruning reclaims room once entries go idle.
func TestDigestSessionsCapped(t *testing.T) {
	resetDigestSessions()
	t.Cleanup(resetDigestSessions)
	now := time.Now()
	digestSessions.Lock()
	for i := 0; i < maxDigestSessions; i++ {
		digestSessions.m[fmt.Sprint("k", i)] = &digestSession{firstSeen: now, lastSeen: now}
	}
	digestSessions.Unlock()
	if withDigestSession("new", now, func(*digestSession) {}) {
		t.Fatal("tracked a new session past the cap")
	}
	if n := len(digestSessions.m); n != maxDigestSessions {
		t.Fatalf("map grew to %d", n)
	}
	digestSessions.Lock()
	digestSessions.m["k0"].lastSeen = now.Add(-3 * time.Hour)
	digestSessions.lastPrune = time.Time{}
	digestSessions.Unlock()
	if !withDigestSession("new", now, func(*digestSession) {}) {
		t.Fatal("no room after an idle session was pruned")
	}
}
