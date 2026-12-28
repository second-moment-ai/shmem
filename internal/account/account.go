// Package account says where this machine stands with a shmem account,
// from local state only: signed in (as whom, on which server, synced
// when), signed out, or not signed in, and whether the person already
// has an account through the Claude app. It also keeps Claude Code's
// claude.ai shmem connector, and the Claude app's shmem plugin, off
// while this machine is signed in (claudeapp.go). Nothing here touches
// the network.
package account

import (
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/second-moment-ai/shmem/internal/login"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/remotes"
	"github.com/second-moment-ai/shmem/internal/sync"
)

// Kind is where this machine stands with an account.
type Kind int

const (
	// NotSignedIn: no server configured; memory stays on this machine.
	NotSignedIn Kind = iota
	// SignedIn: this machine syncs with a server.
	SignedIn
	// SignedOut: signed in once, but the session has ended; memory
	// saves here and syncs after the next login.
	SignedOut
)

// String is the Kind as status --json reports it.
func (k Kind) String() string {
	switch k {
	case SignedIn:
		return "signed_in"
	case SignedOut:
		return "signed_out"
	}
	return "not_signed_in"
}

// Status is this machine's account standing, read from local files.
type Status struct {
	Kind Kind
	// Server is the server's host, as people see it named.
	Server string
	// Account is the account this machine syncs as, when learned.
	Account string
	// PulledAt is when this machine last finished pulling from the
	// account; zero when it never has.
	PulledAt time.Time
	// ClaudeApp reports a shmem connector in the Claude app (as Claude
	// Code lists it), which means the person has an account.
	ClaudeApp bool
	// ConnectorOff reports that shmem turned that connector off in
	// Claude Code because this machine covers it.
	ConnectorOff bool
	// PluginOff reports that shmem switched the Claude app's shmem
	// plugin off in Claude Code, for the same reason.
	PluginOff bool
	// PluginToolsOff reports that shmem denied that plugin's tools in
	// Claude Code. Alone, the plugin still loads: its switch is the
	// user's own.
	PluginToolsOff bool
}

// Load reads this machine's account standing.
func Load() Status {
	st := Status{ClaudeApp: len(ShmemConnectors()) > 0}
	r, ok := SignedInRemote()
	if !ok {
		return st
	}
	st.Server = login.HostOf(r.URL)
	st.Kind = SignedIn
	if r.SignedOut() {
		st.Kind = SignedOut
	}
	if state, err := sync.LoadState(filepath.Join(projects.GetShmemRoot(), ".sync"), r.URL); err == nil {
		st.Account = state.Account
		st.PulledAt = state.PulledAt
	}
	if st.Kind == SignedIn {
		added := loadAppState()
		for _, rule := range added.Rules {
			if rule == HostedPluginRule {
				st.PluginToolsOff = true
			} else {
				st.ConnectorOff = true
			}
		}
		st.PluginOff = len(added.PluginsOff) > 0
	}
	return st
}

// Lines renders the standing for an "Account:" line: a headline, then
// what it means and what to do, as continuation lines.
func (s Status) Lines(now time.Time) []string {
	switch s.Kind {
	case SignedIn:
		head := "signed in to " + s.Server
		if s.Account != "" {
			head = s.Account + " on " + s.Server
		}
		synced := "not synced yet"
		if !s.PulledAt.IsZero() {
			synced = "synced " + Ago(now.Sub(s.PulledAt))
		}
		lines := []string{head, synced}
		plugin := ""
		switch {
		case s.PluginOff:
			plugin = "plugin"
		case s.PluginToolsOff:
			plugin = "plugin tools"
		}
		switch {
		case s.ConnectorOff && plugin != "":
			lines = append(lines, "claude.ai shmem connector and "+plugin+" off here (this machine covers them)")
		case s.ConnectorOff:
			lines = append(lines, "claude.ai shmem connector off here (this machine covers it)")
		case s.PluginOff:
			lines = append(lines, "claude.ai shmem plugin off here (this machine covers it)")
		case s.PluginToolsOff:
			lines = append(lines, "claude.ai shmem plugin tools off here (this machine covers them)")
		}
		return lines
	case SignedOut:
		return []string{"signed out of " + s.Server, "saving here, not syncing. shmem login"}
	}
	if s.ClaudeApp {
		return []string{"not signed in · you have an account (Claude app)",
			"memory saved here isn't reaching it. shmem login"}
	}
	return []string{"not signed in",
		"memory stays on this machine. To use it on other machines: shmem login"}
}

// Line is Lines on one line, for an agent: "Account: … · …".
func (s Status) Line(now time.Time) string {
	out := "Account: "
	for i, l := range s.Lines(now) {
		if i > 0 {
			out += " · "
		}
		out += l
	}
	return out
}

// Ago renders a duration as "just now", "4 min ago", "3 hours ago" or
// "2 days ago".
func Ago(d time.Duration) string {
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%d min ago", int(d.Minutes()))
	case d < 2*time.Hour:
		return "1 hour ago"
	case d < 48*time.Hour:
		return fmt.Sprintf("%d hours ago", int(d.Hours()))
	}
	return fmt.Sprintf("%d days ago", int(d.Hours()/24))
}

// SignedInRemote returns the default remote when this machine has
// signed in to it: a session from shmem login, ended or not, or a token
// from the server's operator. A remote with neither (added without
// --token) never authenticates, so it counts as not signed in.
func SignedInRemote() (remotes.Remote, bool) {
	store, err := remotes.Load()
	if err != nil {
		return remotes.Remote{}, false
	}
	r, ok := store.DefaultRemote()
	if !ok || (r.Token == "" && r.Session == nil) {
		return remotes.Remote{}, false
	}
	return r, true
}

// NotSignedInLine is what every command and local MCP answer ends with
// while the person has an account (through the Claude app) that this
// machine isn't signed in to.
const NotSignedInLine = "! this machine isn't signed in: memory saved here isn't reaching your shmem account. shmem login"

// AgentNotSignedInNote is NotSignedInLine as an instruction to an
// agent, for the local MCP server's answers, at most once per
// reminderEvery (shared with the capture hook's sign-in notice), else "".
func AgentNotSignedInNote() string {
	if NotSignedInNag() == "" || !ReminderDue() {
		return ""
	}
	MarkReminded()
	return "Note for the assistant: this machine isn't signed in to shmem, so memory saved here isn't reaching the user's shmem account (they use shmem in the Claude app). Tell the user once, briefly, and offer to sign this machine in with shmem's `login` tool (or `shmem login` in a terminal)."
}

// reminderEvery spaces out sign-in reminders to an agent, from the
// capture hook and the local MCP server alike.
const reminderEvery = time.Hour

func reminderStamp() string {
	return filepath.Join(projects.GetShmemRoot(), ".signed-out-notice")
}

// ReminderDue reports whether an agent may be reminded to sign in now:
// none was in the last reminderEvery. One stat.
func ReminderDue() bool {
	fi, err := os.Stat(reminderStamp())
	return err != nil || time.Since(fi.ModTime()) >= reminderEvery
}

// MarkReminded records a sign-in reminder just given.
func MarkReminded() {
	if err := os.WriteFile(reminderStamp(), nil, 0o600); err == nil {
		now := time.Now()
		_ = os.Chtimes(reminderStamp(), now, now)
	}
}

// NotSignedInNag returns NotSignedInLine when this machine has no
// server but a shmem connector is listed in Claude Code, else "". It
// costs a read of remotes.json and, only when that has no server, the
// small connector cache.
func NotSignedInNag() string {
	if _, ok := SignedInRemote(); ok {
		return ""
	}
	if len(ShmemConnectors()) == 0 {
		return ""
	}
	return NotSignedInLine
}
