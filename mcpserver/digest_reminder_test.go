package mcpserver

import (
	"strings"
	"testing"
	"time"
)

func resetDigestSessions() {
	digestSessions.Lock()
	digestSessions.m = map[string]*digestSession{}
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
	if digestReminder(nil, true) == "" {
		t.Fatal("no reminder after an hour without a digest")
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
