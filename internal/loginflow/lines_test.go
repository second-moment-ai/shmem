package loginflow

import (
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/login"
	"github.com/second-moment-ai/shmem/internal/qasetup"
)

func TestCountAndThousands(t *testing.T) {
	for n, want := range map[int]string{0: "0 memories", 1: "1 memory", 999: "999 memories", 9412: "9,412 memories", 1234567: "1,234,567 memories"} {
		if got := Count(n, "memory", "memories"); got != want {
			t.Errorf("Count(%d) = %q, want %q", n, got, want)
		}
	}
}

func TestSpan(t *testing.T) {
	now := time.Date(2026, 11, 12, 15, 0, 0, 0, time.Local)
	for _, tc := range []struct {
		first, last time.Time
		want        string
	}{
		{time.Date(2026, 3, 3, 9, 0, 0, 0, time.Local), now, "Mar 3 – today"},
		{time.Date(2025, 11, 2, 9, 0, 0, 0, time.Local), time.Date(2026, 1, 4, 9, 0, 0, 0, time.Local), "Nov 2, 2025 – Jan 4"},
		{now.Add(-time.Hour), now, "today"},
		{time.Time{}, now, ""},
	} {
		if got := Span(tc.first, tc.last, now); got != tc.want {
			t.Errorf("Span = %q, want %q", got, tc.want)
		}
	}
}

func TestResultLines(t *testing.T) {
	now := time.Date(2026, 11, 12, 15, 0, 0, 0, time.Local)
	first := time.Date(2026, 3, 3, 9, 0, 0, 0, time.Local)
	if got := UploadLine(9412, first, now, false, now); got != "  ✓ uploaded 9,412 memories from this machine (Mar 3 – today)" {
		t.Errorf("UploadLine = %q", got)
	}
	if got := UploadLine(9412, first, now, true, now); !strings.HasSuffix(got, "(Mar 3 – today), in the background") {
		t.Errorf("background UploadLine = %q", got)
	}
	for _, tc := range []struct {
		got, want string
	}{
		{DownloadedLine(2140, []string{"laptop"}), "  ✓ downloaded 2,140 memories from the last 30 days, from laptop"},
		{DownloadedLine(1, nil), "  ✓ downloaded 1 memory from the last 30 days"},
		{DownloadedLine(5, []string{"a", "b"}), "  ✓ downloaded 5 memories from the last 30 days, from a and b"},
		{DownloadedLine(5, []string{"a", "b", "c"}), "  ✓ downloaded 5 memories from the last 30 days, from a and 2 other machines"},
		{DownloadedSinceLine(3, []string{"laptop"}), "  ✓ downloaded 3 new memories, from laptop"},
		{AlreadyUploadedLine(12), "  ✓ uploaded nothing new: your account already had this machine's 12 memories"},
	} {
		if tc.got != tc.want {
			t.Errorf("got %q, want %q", tc.got, tc.want)
		}
	}
	s := &SignedIn{Account: "dana@example.com", Host: "shmem.example.com", LastSynced: now.Add(-2 * time.Minute)}
	if got := s.Text(now, "shmem login --switch-account"); got != "Already signed in as dana@example.com on shmem.example.com, last synced 2 min ago.\nTo use a different account: shmem login --switch-account" {
		t.Errorf("SignedIn.Text = %q", got)
	}
	c := Closing(&Result{ConnectorURL: "https://shmem.example.com/mcp"}, true)
	if !strings.Contains(c, "Your memory now lives in your account") || !strings.HasSuffix(c, "In the Claude app: add the connector\n  https://shmem.example.com/mcp") {
		t.Errorf("Closing = %q", c)
	}
	if c := Closing(&Result{}, false); strings.Contains(c, "Claude app") || strings.Contains(c, "now lives") {
		t.Errorf("Closing without a connector or upload = %q", c)
	}

	// Who answers from here on, when the server offers to.
	for _, k := range append([]string{qasetup.DetectedVar}, llm.QAProviderChain...) {
		t.Setenv(k, "")
	}
	r := &Result{Host: "shmem.example.com", Answers: true}
	if c := Closing(r, false); !strings.HasPrefix(c, "shmem.example.com answers your questions, so you don't need an API key.") {
		t.Errorf("Closing when the server answers = %q", c)
	}
	t.Setenv("SHMEM_QA_PROVIDER", "openai")
	if c := Closing(r, false); !strings.HasPrefix(c, "Questions are still answered through OpenAI") || !strings.Contains(c, "shmem install --provider account") {
		t.Errorf("Closing with an LLM the person chose = %q", c)
	}
	t.Setenv(qasetup.DetectedVar, "openai")
	if c := Closing(r, false); !strings.HasPrefix(c, "shmem.example.com answers") {
		t.Errorf("Closing with an LLM shmem had found = %q", c)
	}
}

func TestDeniedText(t *testing.T) {
	d := &login.DeniedError{Code: "access_denied", Description: "not a member"}
	got := DeniedText(&login.Plan{Origin: "https://shmem.example.com", AccessNote: "Invite-only. Request access: https://example.com"}, d)
	if got != "shmem.example.com didn't let you in.\nInvite-only. Request access: https://example.com\nNothing changed on this machine." {
		t.Errorf("with a note: %q", got)
	}
	got = DeniedText(&login.Plan{Origin: "https://mem.example.org"}, d)
	if got != "mem.example.org didn't let you in. (access_denied: not a member)\nNothing changed on this machine." {
		t.Errorf("without a note: %q", got)
	}
	// Anything but a refusal keeps the provider's error, note or not.
	d = &login.DeniedError{Code: "temporarily_unavailable", Description: "try later"}
	got = DeniedText(&login.Plan{Origin: "https://shmem.example.com", AccessNote: "Invite-only."}, d)
	if got != "Sign-in to shmem.example.com failed at its identity provider (temporarily_unavailable: try later).\nNothing changed on this machine." {
		t.Errorf("an outage: %q", got)
	}
}

func TestSameServer(t *testing.T) {
	if !SameServer("https://a.example.com/mcp", "https://A.example.com/mcp/") || SameServer("https://a.example.com/mcp", "https://b.example.com/mcp") {
		t.Error("SameServer")
	}
}
