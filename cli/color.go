package cli

import (
	"os"

	"github.com/mattn/go-isatty"
)

// colorOn reports whether human-facing output may use ANSI styling: only
// when stdout is a terminal that interprets escape codes, and never under
// NO_COLOR (no-color.org) or TERM=dumb. It is checked per call, not cached,
// because install swaps os.Stdout while it runs quiet helpers.
func colorOn() bool {
	if os.Getenv("NO_COLOR") != "" || os.Getenv("TERM") == "dumb" {
		return false
	}
	return isatty.IsTerminal(os.Stdout.Fd()) && enableVT(os.Stdout)
}

func paint(code, s string) string {
	if s == "" || !colorOn() {
		return s
	}
	return "\x1b[" + code + "m" + s + "\x1b[0m"
}

func bold(s string) string   { return paint("1", s) }
func dim(s string) string    { return paint("2", s) }
func red(s string) string    { return paint("31", s) }
func green(s string) string  { return paint("32", s) }
func yellow(s string) string { return paint("33", s) }
func cyan(s string) string   { return paint("36", s) }

// Status marks for setup output: done, failed, needs attention, and a
// neutral note.
func markOK() string   { return green("✓") }
func markFail() string { return red("✗") }
func markWarn() string { return yellow("!") }
func markNote() string { return dim("·") }
