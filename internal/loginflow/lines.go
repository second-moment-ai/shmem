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

// UploadLine says what this machine uploaded (or, background, is
// uploading) to the account.
func UploadLine(n int, first, last time.Time, background bool, now time.Time) string {
	verb := "uploaded"
	if background {
		verb = "uploading"
	}
	line := fmt.Sprintf("  ✓ %s %s from this machine", verb, Count(n, "memory", "memories"))
	if s := Span(first, last, now); s != "" {
		line += "\n    (" + s + ")"
	}
	if background {
		line += ", in the background"
	}
	return line
}

// AlreadyUploadedLine is for memories the account already had.
func AlreadyUploadedLine(n int) string {
	return fmt.Sprintf("  ✓ your account already had this machine's %s", Count(n, "memory", "memories"))
}

// CaughtUpLine says what came down from the account in the first
// catch-up (the last 30 days), and from which machines.
func CaughtUpLine(n int, machines []string) string {
	line := "  ✓ caught up on the last 30 days: " + Count(n, "memory", "memories")
	switch len(machines) {
	case 0:
	case 1:
		line += "\n    from " + machines[0]
	case 2:
		line += "\n    from " + machines[0] + " and " + machines[1]
	default:
		line += fmt.Sprintf("\n    from %s and %d other machines", machines[0], len(machines)-1)
	}
	return line
}

// NoOtherMachinesLine is for an account no other machine has written
// to recently.
const NoOtherMachinesLine = "  · no other machines on this account yet"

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

// CaughtUpSinceLine says what came down from the account since this
// machine last synced.
func CaughtUpSinceLine(n int, machines []string) string {
	return strings.Replace(CaughtUpLine(n, machines), "caught up on the last 30 days: ", "caught up: ", 1)
}

// OlderDownloadingLine follows a first catch-up whose older memories
// download in the background.
const OlderDownloadingLine = "  · older memories are downloading in the\n    background. shmem status shows when it's done"

// CatchingUpLine is the MCP tool's first-sync line for a machine with
// nothing to upload.
const CatchingUpLine = "  ✓ catching up on the last 30 days from your account, in the background"

// SavedWhileSignedOutLine is for memory that waited in the push queue
// while this machine was signed out, and went up at sign-in.
func SavedWhileSignedOutLine(n int) string {
	return fmt.Sprintf("  ✓ uploaded %s saved while signed out", Count(n, "memory", "memories"))
}

// The line a login prints before its catch-up, which can take a while:
// login isn't done until the result lines that follow.
const (
	CatchingUpFirstLine = "  · catching up on the last 30 days…"
	CatchingUpAgainLine = "  · catching up…"
)
