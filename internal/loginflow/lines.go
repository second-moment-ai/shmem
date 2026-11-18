package loginflow

import (
	"fmt"
	"strings"
	"time"
)

// The words login uses, for the CLI and the MCP tool alike. They talk
// about memory, machines and the account, never remotes or facts.

// Count is n with the right noun: "1 memory", "9,412 memories".
func Count(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return Thousands(n) + " " + many
}

// Thousands writes n with comma separators.
func Thousands(n int) string {
	s := fmt.Sprint(n)
	if n < 0 {
		return "-" + Thousands(-n)
	}
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

// Span is a date range as people say it: "Mar 3 – today",
// "Nov 2, 2025 – Jan 4". "" when first is zero.
func Span(first, last, now time.Time) string {
	if first.IsZero() {
		return ""
	}
	day := func(t time.Time) string {
		t = t.Local()
		y, m, d := t.Date()
		ny, nm, nd := now.Local().Date()
		switch {
		case y == ny && m == nm && d == nd:
			return "today"
		case y == ny:
			return t.Format("Jan 2")
		}
		return t.Format("Jan 2, 2006")
	}
	a, b := day(first), day(last)
	if a == b {
		return a
	}
	return a + " – " + b
}

// Ago is a time as "2 min ago", "3 hours ago", "Nov 3".
func Ago(t, now time.Time) string {
	d := now.Sub(t)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%d min ago", int(d/time.Minute))
	case d < 2*time.Hour:
		return "1 hour ago"
	case d < 24*time.Hour:
		return fmt.Sprintf("%d hours ago", int(d/time.Hour))
	case d < 48*time.Hour:
		return "yesterday"
	}
	return t.Local().Format("Jan 2")
}

// Text says this machine is already signed in. switchHint is how
// to use another account: a CLI flag or the tool argument.
func (s *SignedIn) Text(now time.Time, switchHint string) string {
	var b strings.Builder
	b.WriteString("Already signed in")
	if s.Account != "" {
		b.WriteString(" as " + s.Account)
	}
	b.WriteString(" on " + s.Host)
	if !s.LastSynced.IsZero() {
		b.WriteString(", last synced " + Ago(s.LastSynced, now))
	}
	b.WriteString(".\nTo use a different account: " + switchHint)
	return b.String()
}

// SignedInLine is the first result line.
func SignedInLine(account string) string {
	if account == "" {
		return "  ✓ signed in"
	}
	return "  ✓ signed in as " + account
}

// Login reports both directions of its first sync with parallel
// words: "uploaded" for this machine's memory going up, "downloaded"
// for what other machines put in the account coming down.

// UploadLine says what this machine uploaded (or, background, is
// uploading) to the account: all of its memory, over the given span.
func UploadLine(n int, first, last time.Time, background bool, now time.Time) string {
	verb := "uploaded"
	if background {
		verb = "uploading"
	}
	line := fmt.Sprintf("  ✓ %s %s from this machine", verb, Count(n, "memory", "memories"))
	if s := Span(first, last, now); s != "" {
		line += " (" + s + ")"
	}
	if background {
		line += ", in the background"
	}
	return line
}

// AlreadyUploadedLine is for memories the account already had.
func AlreadyUploadedLine(n int) string {
	return fmt.Sprintf("  ✓ uploaded nothing new: your account already had this machine's %s", Count(n, "memory", "memories"))
}

// DownloadedLine says what came down from the account in the first
// download (the last 30 days), and from which machines.
func DownloadedLine(n int, machines []string) string {
	return "  ✓ downloaded " + Count(n, "memory", "memories") + " from the last 30 days" + fromMachines(machines)
}

// DownloadedSinceLine says what came down from the account since this
// machine last synced.
func DownloadedSinceLine(n int, machines []string) string {
	return "  ✓ downloaded " + Count(n, "new memory", "new memories") + fromMachines(machines)
}

// fromMachines names at most two machines.
func fromMachines(machines []string) string {
	switch len(machines) {
	case 0:
		return ""
	case 1:
		return ", from " + machines[0]
	case 2:
		return ", from " + machines[0] + " and " + machines[1]
	default:
		return fmt.Sprintf(", from %s and %d other machines", machines[0], len(machines)-1)
	}
}

// NothingToDownloadLine is for an account no other machine has written
// to recently.
const NothingToDownloadLine = "  · nothing to download: no other machines on this account yet"

// EmptyAccountLine is for a sign-in with nothing to upload or download.
const EmptyAccountLine = "  · nothing to sync yet: memory saved here from now on goes to your account"

// Closing is what a login ends with: where the memory lives now, and
// how to reach it from another machine and the Claude app.
func Closing(r *Result, uploaded bool) string {
	var b strings.Builder
	if uploaded {
		b.WriteString("Your memory now lives in your account as well as on this machine.\n" +
			"It's private to you, and it stays in sync from here on.\n\n")
	}
	b.WriteString("On another machine: install shmem, then shmem login.")
	if r.ConnectorURL != "" {
		b.WriteString("\nIn the Claude app: add the connector\n  " + r.ConnectorURL)
	}
	return b.String()
}

// OlderDownloadingLine follows a first download whose older memories
// download in the background.
const OlderDownloadingLine = "  · downloading older memories in the background; shmem status shows when it's done"

// DownloadingInBackgroundLine is the MCP tool's first-sync line: the
// sync it starts runs detached.
const DownloadingInBackgroundLine = "  ✓ downloading the last 30 days from your account, in the background"

// SavedWhileSignedOutLine is for memory that waited in the push queue
// while this machine was signed out, and went up at sign-in.
func SavedWhileSignedOutLine(n int) string {
	return fmt.Sprintf("  ✓ uploaded %s saved while signed out", Count(n, "memory", "memories"))
}

// DownloadingLine is what a login prints before its download, which
// can take a while, when its output isn't a terminal (often an agent
// reading a backgrounded login): it says login isn't done until the
// result lines that follow. On a terminal a progress line stands in.
const DownloadingLine = "  · downloading from your account…"

// DownloadProgress is the terminal's progress line for a download.
func DownloadProgress(n int, first bool) string {
	if first {
		return "  downloading the last 30 days… " + Thousands(n)
	}
	return "  downloading… " + Thousands(n)
}
