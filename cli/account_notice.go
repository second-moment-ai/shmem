package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/spf13/cobra"

	"github.com/second-moment-ai/shmem/internal/account"
	"github.com/second-moment-ai/shmem/internal/pending"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/remotes"
)

// accountNoticeSkip lists the top-level commands that don't end with an
// account notice: hooks speak to the agent instead (deliverHookContext),
// status shows the standing in its Account line, and login, logout and
// install are themselves about signing in.
var accountNoticeSkip = map[string]bool{
	"hook": true, "login": true, "logout": true, "install": true,
	"status": true, "init": true, "upgrade": true, "help": true,
	"completion": true, "__complete": true, "__completeNoDesc": true,
}

// printAccountNotice ends a command with one stderr line when this
// machine's memory isn't reaching the account: its sign-in has ended,
// or it was never signed in while the person uses shmem in the Claude
// app. stderr keeps it out of piped and --json output.
func printAccountNotice(cmd *cobra.Command) {
	top := cmd
	for top.HasParent() && top.Parent().HasParent() {
		top = top.Parent()
	}
	if accountNoticeSkip[top.Name()] || (top.Name() == "admin" && cmd.Name() == "status") {
		return
	}
	if os.Getenv("SHMEM_QUIET") != "" {
		return
	}
	store, err := remotes.Load()
	if err != nil {
		return
	}
	if r, ok := store.DefaultRemote(); ok {
		if r.SignedOut() {
			remotes.WarnSignedOut(r.URL, false)
		}
		return
	}
	if nag := account.NotSignedInNag(); nag != "" {
		fmt.Fprintln(os.Stderr, nag)
	}
}

// The connector wiring, as vars so tests keep off the real Claude Code
// settings.
var (
	connectorsOnLogin  = account.DisableConnectors
	connectorsOnLogout = account.RestoreConnectors
	connectorsSync     = account.SyncConnectors
	connectorsDaily    = account.DailyConnectorCheck
)

// claudeAppSignedIn turns off Claude Code's claude.ai shmem connector
// now that this machine is signed in: local shmem covers the same
// account. Silent, and best-effort: the capture hook retries daily.
func claudeAppSignedIn() {
	_ = connectorsOnLogin()
}

// claudeAppSignedOut turns the connector back on by removing the rules
// shmem wrote, since the connector is now the only way to the account.
func claudeAppSignedOut() {
	if err := connectorsOnLogout(); err != nil {
		fmt.Fprintf(os.Stderr, "note: couldn't turn the claude.ai shmem connector back on in Claude Code: %v\n", err)
	}
}

// unsentCount is how many memories wait in the upload queue, read
// without creating it.
func unsentCount() int {
	dir := filepath.Join(projects.GetShmemRoot(), "pending")
	if _, err := os.Stat(dir); err != nil {
		return 0
	}
	q, err := pending.Open(dir)
	if err != nil {
		return 0
	}
	defer q.Close()
	st, err := q.Stats()
	if err != nil {
		return 0
	}
	return st.Pending
}

// printUnsent tells logout's user about memories that hadn't uploaded:
// they aren't lost, and they upload at the next sign-in.
func printUnsent(n int) {
	switch {
	case n == 1:
		fmt.Println("1 recent memory hadn't uploaded yet. It'll upload if you sign in again.")
	case n > 1:
		fmt.Printf("%d recent memories hadn't uploaded yet. They'll upload if you sign in again.\n", n)
	}
}

// signInHow is how an agent should offer to sign the user in: through
// shmem's MCP login tool when the agent has the local shmem MCP server,
// else with the CLI.
func signInHow(agent, cwd string) string {
	if agentHasShmemMCP(agent, cwd) {
		return "with shmem's MCP `login` tool (or `shmem login` in a terminal)"
	}
	return "by running `shmem login`"
}

// agentHasShmemMCP reports whether the agent behind a hook has the
// local shmem MCP server configured, as install writes it.
func agentHasShmemMCP(agent, cwd string) bool {
	switch agent {
	case "codex-cli", "codex":
		dir, err := codexHomeDir()
		return err == nil && fileMentions(filepath.Join(dir, "config.toml"), "shmem-mcp")
	case "gemini-cli", "gemini":
		dir := geminiConfigDir()
		return dir != "" && fileMentions(filepath.Join(dir, "settings.json"), "shmem-mcp")
	case "opencode":
		dir := openCodeConfigDir()
		return dir != "" && fileMentions(filepath.Join(dir, "opencode.json"), "shmem-mcp")
	}
	return checkMCP(cwd)
}

// claudeAppNotice tells the agent that the user has a shmem account
// through the Claude app but this machine isn't signed in to it ("" in
// any other case).
func claudeAppNotice(signIn string) string {
	if account.NotSignedInNag() == "" {
		return ""
	}
	return "The user has a shmem account (they use shmem in the Claude app), but this machine isn't signed in to it: memory saved here isn't reaching their account. Tell the user briefly, and offer to sign this machine in " + signIn + ". It's usually one click in the browser."
}

// signInReminderEvery spaces out the sign-in notice, so the agent isn't
// told on every prompt.
const signInReminderEvery = time.Hour

// signInReminder is the hook's nudge to sign in, at most once per
// signInReminderEvery: this machine's sign-in has ended, or it was
// never signed in while the user has an account through the Claude app.
func signInReminder(cwd, agent string) string {
	// The stamp first: on most prompts nothing is due, and working out
	// how the agent can sign in reads agent config.
	stamp := filepath.Join(projects.GetShmemRoot(), ".signed-out-notice")
	if fi, err := os.Stat(stamp); err == nil && time.Since(fi.ModTime()) < signInReminderEvery {
		return ""
	}
	notice := signedOutNotice
	if signedOutNotice("") == "" {
		if account.NotSignedInNag() == "" {
			return ""
		}
		notice = claudeAppNotice
	}
	msg := notice(signInHow(agent, cwd))
	if msg == "" {
		return ""
	}
	_ = os.WriteFile(stamp, nil, 0o600)
	_ = os.Chtimes(stamp, time.Now(), time.Now())
	return msg
}
