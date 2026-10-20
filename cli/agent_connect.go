package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/spf13/cobra"

	"github.com/second-moment-ai/shmem/internal/projects"
)

// Agents installed after shmem are connected the next time shmem runs, so
// nobody has to remember to rerun `shmem install`. Install records every
// agent it saw; later runs wire and import any agent that has appeared
// since. Only agents that are new since the last look are touched: one
// that was present and left unwired (install --for another agent, or
// hooks the user removed) stays as the user left it.

// agentsSeenFile records which agents shmem has already accounted for.
type agentsSeenFile struct {
	Seen      map[string]time.Time `json:"seen"`
	CheckedAt time.Time            `json:"checked_at"`
}

// hookConnectInterval spaces out the check when a hook runs it: hooks fire
// on every agent turn, and a new agent showing up within a day is soon
// enough.
const hookConnectInterval = 24 * time.Hour

// agentConnectImports maps an agent to the importer for its history.
var agentConnectImports = map[string]string{
	"claude-code": "shmem import --from claude-code",
	"codex-cli":   "shmem import --from codex-cli",
	"opencode":    "shmem import --from opencode",
}

func agentsSeenPath() string {
	return filepath.Join(projects.GetShmemRoot(), "agents.json")
}

func loadAgentsSeen() (agentsSeenFile, bool) {
	var f agentsSeenFile
	data, err := os.ReadFile(agentsSeenPath())
	if err != nil || json.Unmarshal(data, &f) != nil {
		return agentsSeenFile{Seen: map[string]time.Time{}}, false
	}
	if f.Seen == nil {
		f.Seen = map[string]time.Time{}
	}
	return f, true
}

func saveAgentsSeen(f agentsSeenFile) {
	data, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return
	}
	path := agentsSeenPath()
	if os.MkdirAll(filepath.Dir(path), 0o700) != nil {
		return
	}
	_ = os.WriteFile(path, append(data, '\n'), 0o600)
}

// recordPresentAgents marks every agent on this machine as seen. Install
// calls it after wiring, so later runs only act on agents installed since.
func recordPresentAgents() {
	f, _ := loadAgentsSeen()
	now := time.Now().UTC()
	for _, h := range installHosts() {
		if _, ok := f.Seen[h.name]; !ok && h.present() {
			f.Seen[h.name] = now
		}
	}
	f.CheckedAt = now
	saveAgentsSeen(f)
}

// connectNewAgents wires each agent that has appeared since shmem last
// looked, imports its history, and reports each on out. A machine shmem
// has never recorded (set up before this existed) is only recorded: the
// agents on it were already there, wired or not by the user's choice.
func connectNewAgents(out io.Writer) {
	f, known := loadAgentsSeen()
	if !known {
		recordPresentAgents()
		return
	}
	now := time.Now().UTC()
	f.CheckedAt = now
	var fresh []installHost
	for _, h := range installHosts() {
		if _, ok := f.Seen[h.name]; !ok && h.present() {
			fresh = append(fresh, h)
			f.Seen[h.name] = now
		}
	}
	saveAgentsSeen(f)
	if len(fresh) == 0 {
		return
	}

	shmemCmd, shmemMCP := resolveBinaryPaths()
	for _, h := range fresh {
		if err := quietly(func() error { return h.wire(shmemCmd, shmemMCP) }); err != nil {
			fmt.Fprintf(out, "shmem: found %s, but couldn't connect it: %v\nRun `shmem install` to retry.\n", h.label, err)
			continue
		}
		msg := fmt.Sprintf("shmem: connected %s, installed since setup", h.label)
		if hint, ok := agentConnectImports[h.name]; ok {
			before, _ := cheapFactCount()
			if quietly(importersByHint[hint]) == nil {
				if after, _ := cheapFactCount(); after > before {
					msg += fmt.Sprintf("; imported %d memories from its past sessions", after-before)
				}
			}
		}
		fmt.Fprintln(out, msg+".")
	}
}

// maybeConnectNewAgents runs connectNewAgents after a command, unless the
// command is setup itself, shmem isn't set up yet, or the run is an
// agent CLI answering for shmem. Hooks check at most daily and silently.
func maybeConnectNewAgents(cmd *cobra.Command) {
	if cmd == nil || os.Getenv("SHMEM_INCOGNITO") != "" || !hasExistingShmemConfig() {
		return
	}
	switch cmd.Name() {
	case "install", "init", "uninstall", "upgrade", "help", "completion", "docs", "shmem":
		return
	}
	inHook := false
	for c := cmd; c != nil; c = c.Parent() {
		if c.Name() == "hook" {
			inHook = true
		}
	}
	if !inHook {
		connectNewAgents(os.Stderr)
		return
	}
	if f, ok := loadAgentsSeen(); ok && time.Since(f.CheckedAt) < hookConnectInterval {
		return
	}
	connectNewAgents(io.Discard)
}
