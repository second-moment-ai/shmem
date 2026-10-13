package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/staging"
)

// Hook glue for the scan pipeline. The Stop hook cheaply gates and
// spawns a detached `shmem share scan --quiet`; the UserPromptSubmit
// hook surfaces the scan delta (new drafts to offer, auto-shares to
// announce) to the agent as additionalContext with the user's next
// message. The delivery cursor is separate from the scan cursor and
// from status's fixed window — an agent consuming a delta can never
// hide anything from the human surfaces.
//
// Sharing is off by default (opt-in via SHMEM_SHARING=on), so neither
// surface does anything until the user enables it; once on,
// SHMEM_SCAN=off disables both spawning and delivery.

// maybeSpawnScan is called from the Stop hook after a successful
// capture. It must stay cheap (the hook has a 10s budget): a state
// read, one counting query, then a detached spawn that does the real
// work outside the hook's lifetime. staging.ShouldScan is the ONE
// ambient gate every surface shares.
func maybeSpawnScan(cwd string) {
	root := projects.GetShmemRoot()
	if !staging.ShouldScan(root, projects.GetActiveDBPath(), getCallerUser()) {
		return
	}

	exe, err := os.Executable()
	if err != nil {
		return
	}
	project := ""
	if cwd != "" {
		if tag := projects.ResolveProjectTagFromCwd(cwd); tag != "default" {
			project = tag
		}
	}
	args := []string{"share", "scan", "--quiet"}
	if project != "" {
		args = append(args, "--project", project)
	}
	c := exec.Command(exe, args...)
	c.Stdout, c.Stderr, c.Stdin = nil, nil, nil
	if err := c.Start(); err != nil {
		return
	}
	c.Process.Release()
}

// deliverHookContext is called from the UserPromptSubmit hook. It
// prints the Claude Code hook JSON that injects what shmem has to tell
// the agent as additionalContext, if anything: a signed-out warning,
// and the scan delta.
func deliverHookContext() {
	var parts []string
	for _, p := range []string{signedOutReminder(), scanDelta()} {
		if p != "" {
			parts = append(parts, p)
		}
	}
	if len(parts) == 0 {
		return
	}
	out := map[string]any{
		"hookSpecificOutput": map[string]any{
			"hookEventName":     "UserPromptSubmit",
			"additionalContext": strings.Join(parts, "\n\n"),
		},
	}
	json.NewEncoder(os.Stdout).Encode(out)
}

// scanDelta is a compact status update on what the scan produced since
// the last delivery ("" if nothing): drafts are offered, auto-shares
// are announced.
func scanDelta() string {
	if os.Getenv("SHMEM_SCAN") == "off" {
		return ""
	}
	root := projects.GetShmemRoot()
	if staging.SharingDisabled() {
		return ""
	}
	since := staging.LastDelivered(root)
	if since.IsZero() {
		since = time.Now().Add(-24 * time.Hour)
	}
	delta, err := staging.DeltaSince(root, since)
	if err != nil || delta.Empty() {
		return ""
	}
	staging.SetLastDelivered(root, time.Now())

	var b strings.Builder
	b.WriteString("shmem share update. ")
	if len(delta.AutoShared) > 0 {
		b.WriteString("AUTO-SHARED per the user's share rules (already published — do not ask for approval; at a natural pause, briefly inform the user): ")
		for i, it := range delta.AutoShared {
			if i > 0 {
				b.WriteString("; ")
			}
			fmt.Fprintf(&b, "%q (%s, %s)", it.Title, it.ID, it.Note)
		}
		b.WriteString(". Review: `shmem share log`; pull back: `shmem unshare <fact-id>`. ")
	}
	if len(delta.Drafts) > 0 {
		b.WriteString("NEW share NOMINATIONS are ready (nothing shared yet — nominations are safe): ")
		for i, it := range delta.Drafts {
			if i > 0 {
				b.WriteString("; ")
			}
			kind := fmt.Sprintf("span of %d fact(s)", len(it.SourceIDs))
			if it.DistilledID != "" {
				kind = "distilled fact"
			}
			fmt.Fprintf(&b, "%q (%s, %s)", it.Title, it.ID, kind)
		}
		b.WriteString(". Preview any nomination's exact content first with `shmem share show <n-id>` (or the share_show tool). If (and only if) the user is at a natural pause, briefly offer to share — on yes run `shmem share <n-id>` (or the share_facts tool); on no, `shmem share discard <n-id>` or just drop it.")
	}
	return b.String()
}
