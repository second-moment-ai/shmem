package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"

	"github.com/second-moment-ai/shmem/internal/shareclient"
)

// Hook glue for the scan pipeline. The share scan runs on the server,
// after this machine's captures reach it. The Stop hook starts a
// detached `shmem share fetch-updates`, which moves what the server's
// scans produced into a local inbox; the UserPromptSubmit hook delivers
// the inbox (new drafts to offer, auto-shares to announce) to the agent
// as additionalContext with the user's next message, without waiting on
// the network. The server's delivery cursor is separate from its scan
// cursor and from status's fixed window — an agent consuming updates can
// never hide anything from the human surfaces.
//
// With no remote there is no sharing and neither hook does anything;
// SHMEM_SCAN=off silences the delivery.

// maybeSpawnScan is called from the Stop hook after a successful
// capture. It must stay cheap (the hook has a 10s budget): a file read,
// then a detached spawn that does the network work outside the hook's
// lifetime.
func maybeSpawnScan(string) {
	if os.Getenv("SHMEM_SCAN") == "off" || !hostedEnabled() {
		return
	}
	if !shareclient.FetchDue() {
		return
	}
	exe, err := os.Executable()
	if err != nil {
		return
	}
	c := exec.Command(exe, "share", "fetch-updates")
	c.Stdout, c.Stderr, c.Stdin = nil, nil, nil
	if err := c.Start(); err != nil {
		return
	}
	c.Process.Release()
}

// deliverHookContext is called from the UserPromptSubmit hook. It
// prints the Claude Code hook JSON that injects what shmem has to tell
// the agent as additionalContext, if anything: a nudge to sign in and
// the scan delta.
func deliverHookContext(cwd, agent string) {
	text := hookContext(cwd, agent)
	if text == "" {
		return
	}
	out := map[string]any{
		"hookSpecificOutput": map[string]any{
			"hookEventName":     "UserPromptSubmit",
			"additionalContext": text,
		},
	}
	json.NewEncoder(os.Stdout).Encode(out)
}

// hookContext is what shmem has to tell the agent now, or "". It takes the
// share updates out of the inbox, so call it only where the agent will see
// the result.
func hookContext(cwd, agent string) string {
	var parts []string
	for _, p := range []string{signInReminder(cwd, agent), scanDelta()} {
		if p != "" {
			parts = append(parts, p)
		}
	}
	return strings.Join(parts, "\n\n")
}

// scanDelta is a compact status update on what the scan produced since
// the last delivery ("" if nothing): drafts are offered, auto-shares
// are announced.
func scanDelta() string {
	if os.Getenv("SHMEM_SCAN") == "off" || !hostedEnabled() {
		return ""
	}
	delta := shareclient.TakeInbox()
	if delta.Empty() {
		return ""
	}

	var b strings.Builder
	b.WriteString("shmem share update. ")
	if len(delta.Notices) > 0 {
		b.WriteString("NOTICE for the user from shmem (tell them at a natural pause, in their words): ")
		b.WriteString(strings.Join(delta.Notices, " "))
		b.WriteString(" ")
	}
	if len(delta.AutoShared) > 0 {
		b.WriteString("AUTO-SHARED per the user's share rules (already published — do not ask for approval; at a natural pause, briefly inform the user): ")
		for i, it := range delta.AutoShared {
			if i > 0 {
				b.WriteString("; ")
			}
			fmt.Fprintf(&b, "%q (%s", it.Title, it.ID)
			if it.Note != "" {
				fmt.Fprintf(&b, ", %s", it.Note)
			}
			b.WriteString(")")
		}
		b.WriteString(". Review: `shmem share log`; pull back: `shmem unshare <n-id>`. ")
	}
	if len(delta.Drafts) > 0 {
		b.WriteString("NEW share NOMINATIONS are ready (nothing shared yet — nominations are safe): ")
		for i, it := range delta.Drafts {
			if i > 0 {
				b.WriteString("; ")
			}
			fmt.Fprintf(&b, "%q (%s, %s)", it.Title, it.ID, it.Kind())
		}
		b.WriteString(". Preview any nomination's exact content first with `shmem share show <n-id>` (or the share_show tool). If (and only if) the user is at a natural pause, briefly offer to share — on yes run `shmem share <n-id>` (or the share_facts tool); on no, `shmem share discard <n-id>` or just drop it.")
	}
	return b.String()
}
