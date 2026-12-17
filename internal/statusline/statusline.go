// Package statusline renders `shmem statusline`: one line for an agent
// harness's status bar, such as Claude Code's statusLine command, scoped
// to the session the harness names on stdin.
//
// The harness runs it after every assistant message, so it must be fast
// and must never fail. cmd/shmem dispatches to Main before any of the
// CLI's setup (cobra, agent auto-connect, telemetry, update checks), and
// this package imports only the standard library, internal/config (to
// read ~/.shmem/.env) and internal/usage, which opens the store's
// shmem.db read-only, runs no migration, and reads only the usage log. Never import the store, sync, remote, llm or qa packages
// from here; statusline_test.go checks the import graph.
package statusline

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/second-moment-ai/shmem/internal/config"
	"github.com/second-moment-ai/shmem/internal/usage"
)

// Input is the part of the harness's status-line JSON this command uses.
// Claude Code sends session_id, cwd, workspace, model, transcript_path
// and more; unknown fields are ignored.
type Input struct {
	SessionID string `json:"session_id"`
	Cwd       string `json:"cwd"`
}

// FailureWindow is how long after a capture failure the line shows the
// warning mark.
var FailureWindow = 30 * time.Minute

// stdinTimeout bounds the wait for stdin, in case it is a pipe nobody
// closes.
var stdinTimeout = 250 * time.Millisecond

// maxInput caps how much of stdin is read.
const maxInput = 1 << 20

// Fallback is what the line says when anything goes wrong.
const Fallback = "shmem"

// Main is `shmem statusline`: it reads the harness JSON from stdin,
// prints one line to stdout, and always returns normally.
func Main() {
	config.LoadShmemEnv()
	Run(os.Stdin, os.Stdout, os.Getenv, time.Now())
}

// Run renders the line for the JSON on in and writes it to out. Every
// error, panic included, prints Fallback instead.
func Run(in io.Reader, out io.Writer, getenv func(string) string, now time.Time) {
	line := Fallback
	defer func() {
		if recover() != nil {
			line = Fallback
		}
		fmt.Fprintln(out, line)
	}()
	inp := readInput(in)
	if inp.SessionID == "" {
		inp.SessionID = usage.SessionFromEnv(getenv)
	}
	st, err := load(dbDir(getenv), inp.SessionID, now)
	if err != nil {
		return
	}
	st.Incognito = getenv("SHMEM_INCOGNITO") != ""
	line = Render(st, useColor(getenv))
}

// State is what the line shows.
type State struct {
	HasSession bool
	Saved      int
	Asks       int
	AsksCited  int
	AsksUsed   int
	// UptakeVerdicts is how many of the session's cited asks have been
	// judged taken up or not; until one has, the used count is left off
	// rather than shown as a misleading 0.
	UptakeVerdicts int
	Recalls        int
	// RecentFailure is a capture failure within FailureWindow: in the
	// session when there is one, anywhere otherwise.
	RecentFailure bool
	Incognito     bool
}

func load(dir, session string, now time.Time) (State, error) {
	st := State{HasSession: session != ""}
	f := usage.Filter{SessionID: session}
	if session == "" {
		// No session to scope to: only health, over the failure window.
		f.Since = now.Add(-FailureWindow)
	}
	s, err := usage.LoadSummary(dir, f)
	if err != nil {
		return st, err
	}
	if session != "" {
		st.Saved, st.Asks, st.AsksCited, st.Recalls = s.Saved, s.Asks, s.AsksCited, s.Recalls
		st.AsksUsed, st.UptakeVerdicts = s.AsksUsed, s.UptakeVerdicts()
	}
	st.RecentFailure = !s.LastFailureTs.IsZero() && now.Sub(s.LastFailureTs) < FailureWindow
	return st, nil
}

const (
	ansiReset  = "\x1b[0m"
	ansiGreen  = "\x1b[32m"
	ansiYellow = "\x1b[33m"
	ansiDim    = "\x1b[2m"
)

// Render formats st as the status line, with ANSI colour when color.
func Render(st State, color bool) string {
	paint := func(code, s string) string {
		if !color {
			return s
		}
		return code + s + ansiReset
	}
	var mark string
	switch {
	case st.Incognito:
		mark = paint(ansiDim, "○")
	case st.RecentFailure:
		mark = paint(ansiYellow, "!")
	default:
		mark = paint(ansiGreen, "●")
	}
	var parts []string
	if st.Saved > 0 {
		parts = append(parts, fmt.Sprintf("%d saved", st.Saved))
	}
	if st.Asks > 0 {
		used := ""
		if st.UptakeVerdicts > 0 {
			used = fmt.Sprintf(", %d used", st.AsksUsed)
		}
		parts = append(parts, fmt.Sprintf("%d %s (%d cited%s)", st.Asks, plural(st.Asks, "ask", "asks"), st.AsksCited, used))
	}
	if st.Recalls > 0 {
		parts = append(parts, fmt.Sprintf("%d %s", st.Recalls, plural(st.Recalls, "recall", "recalls")))
	}
	body := strings.Join(parts, " · ")
	switch {
	case st.Incognito && body == "":
		body = "incognito"
	case st.Incognito:
		body = "incognito · " + body
	case st.RecentFailure && body == "":
		body = "capture failed"
	case st.RecentFailure:
		body += " · capture failed"
	case body == "":
		body = "ready"
	}
	return "shmem " + mark + " " + body
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// readInput reads and decodes the harness JSON. A terminal, an empty or
// invalid body, or a stdin that stays open past stdinTimeout all yield
// the zero Input.
func readInput(in io.Reader) Input {
	var inp Input
	if f, ok := in.(*os.File); ok {
		if fi, err := f.Stat(); err != nil || fi.Mode()&os.ModeCharDevice != 0 {
			return inp
		}
	}
	ch := make(chan []byte, 1)
	go func() {
		b, _ := io.ReadAll(io.LimitReader(in, maxInput))
		ch <- b
	}()
	select {
	case b := <-ch:
		_ = json.Unmarshal(b, &inp)
	case <-time.After(stdinTimeout):
	}
	return inp
}

// dbDir is the store directory whose usage log the line reads, resolved
// as usage.DefaultDir does but through getenv.
func dbDir(getenv func(string) string) string {
	if getenv == nil {
		return usage.DefaultDir()
	}
	for _, k := range []string{"SHMEM_DB_PATH", "SHMEM_TREE_PATH"} {
		if p := getenv(k); p != "" {
			return p
		}
	}
	if root := getenv("SHMEM_ROOT"); root != "" {
		return root + string(os.PathSeparator) + "db"
	}
	return usage.DefaultDir()
}

// useColor reports whether to emit ANSI colour. Status-line output is a
// pipe, so a TTY check would always say no; colour is on unless NO_COLOR
// is set or SHMEM_STATUSLINE_COLOR=off.
func useColor(getenv func(string) string) bool {
	return getenv("NO_COLOR") == "" && getenv("SHMEM_STATUSLINE_COLOR") != "off"
}
