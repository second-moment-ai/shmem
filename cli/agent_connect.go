package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/qasetup"
	"github.com/second-moment-ai/shmem/internal/scope"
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
	// NoImport carries `install --no-import` forward: agents connected
	// later are wired, but their history isn't imported.
	NoImport bool `json:"no_import,omitempty"`
	// Hosts are the agents shmem could wire when the file was written. An
	// agent a later release learns to wire may have been on the machine
	// all along, so it is not "installed since setup": it is recorded and
	// suggested, never wired unasked. Files from before this field get
	// legacyKnownHosts.
	Hosts []string `json:"hosts,omitempty"`
	// Notices are lines for a person that a run with nobody to tell (a
	// hook's) found; the next run that has someone prints and clears them.
	Notices []string `json:"notices,omitempty"`
	// TextVersion is the agentTextVersion the agents' installed text was
	// last brought up to date with.
	TextVersion string `json:"text_version,omitempty"`
	// MuseSetup is the museSetupVersion of the setup steps Muse's agent was
	// last given, or last told about.
	MuseSetup string `json:"muse_setup,omitempty"`
}

// notify queues a line for the user. deliverNotices prints the queue.
func (f *agentsSeenFile) notify(line string) {
	if !slices.Contains(f.Notices, line) {
		f.Notices = append(f.Notices, line)
	}
}

// deliverNotices prints queued notices to out and clears them, unless out
// is io.Discard: a hook's run keeps them for the next run a person sees.
func (f *agentsSeenFile) deliverNotices(out io.Writer) {
	if out == io.Discard || len(f.Notices) == 0 {
		return
	}
	for _, line := range f.Notices {
		fmt.Fprintln(out, line)
	}
	f.Notices = nil
}

// legacyKnownHosts are the agents shmem could wire before agents.json
// recorded Hosts.
var legacyKnownHosts = []string{"claude-code", "codex-cli", "gemini-cli", "opencode"}

// knownHosts is the set of agents f was written with.
func (f agentsSeenFile) knownHosts() map[string]bool {
	hosts := f.Hosts
	if len(hosts) == 0 {
		hosts = legacyKnownHosts
	}
	out := map[string]bool{}
	for _, h := range hosts {
		out[h] = true
	}
	return out
}

func installHostNames() []string {
	var out []string
	for _, h := range installHosts() {
		out = append(out, h.name)
	}
	return out
}

// hookConnectInterval spaces out the check when a hook runs it: hooks fire
// on every agent turn, and a new agent showing up within a day is soon
// enough.
const hookConnectInterval = 24 * time.Hour

// agentConnectImports maps an agent to the importer for its history.
var agentConnectImports = map[string]string{
	"claude-code": "shmem import --from claude-code",
	"codex-cli":   "shmem import --from codex-cli",
	"copilot-cli": "shmem import --from copilot-cli",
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

// saveAgentsSeen writes through a temp file and a rename, so a concurrent
// reader never sees a half-written file.
func saveAgentsSeen(f agentsSeenFile) {
	data, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return
	}
	path := agentsSeenPath()
	if os.MkdirAll(filepath.Dir(path), 0o700) != nil {
		return
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".agents.json.*")
	if err != nil {
		return
	}
	_, werr := tmp.Write(append(data, '\n'))
	cerr := tmp.Close()
	if werr != nil || cerr != nil || os.Rename(tmp.Name(), path) != nil {
		os.Remove(tmp.Name())
	}
}

// lockAgentsSeen takes the lock that serializes connecting, so concurrent
// hooks can't both claim the same agent. Nil when another process holds it.
func lockAgentsSeen() func() {
	return tryLockAgents(agentsSeenPath() + ".lock")
}

// recordPresentAgents marks every agent on this machine as seen, except
// those in failed, whose wiring install couldn't finish: leaving them
// unseen lets a later run retry once the user fixes what blocked it.
// Install calls it after wiring, so later runs only act on agents
// installed since. wired are those it wired now.
func recordPresentAgents(noImport bool, wired, failed map[string]bool) {
	unlock := lockAgentsSeen()
	if unlock == nil {
		return
	}
	defer unlock()
	f, _ := loadAgentsSeen()
	now := time.Now().UTC()
	for _, h := range installHosts() {
		if failed[h.name] {
			delete(f.Seen, h.name)
			continue
		}
		if _, ok := f.Seen[h.name]; !ok && h.present() {
			f.Seen[h.name] = now
		}
	}
	if wired["muse"] {
		// Install has just printed the current steps.
		f.MuseSetup = museSetupVersion()
		f.Notices = slices.DeleteFunc(f.Notices, func(n string) bool { return n == museSetupNotice })
	}
	f.CheckedAt = now
	f.NoImport = noImport
	f.Hosts = installHostNames()
	saveAgentsSeen(f)
}

// freshAgents are the agents present now that f hasn't seen, among those
// shmem could already wire when f was written (see agentsSeenFile.Hosts).
func freshAgents(f agentsSeenFile) []installHost {
	known := f.knownHosts()
	var out []installHost
	for _, h := range installHosts() {
		if _, ok := f.Seen[h.name]; !ok && known[h.name] && h.present() {
			out = append(out, h)
		}
	}
	return out
}

// connectNewAgents wires each agent that has appeared since shmem last
// looked, imports its history, and reports each on out. Like install, it
// then looks for an LLM to answer with when none is set up, so a new
// agent's sign-in answers questions too. An agent is
// recorded as seen only once it's wired, so a failure is retried (and
// reported) on the next run. A machine shmem has never recorded (set up
// before this existed) is only recorded: the agents on it were already
// there, wired or not by the user's choice; each one that isn't wired is
// mentioned once, so a missing capture doesn't go unnoticed. Notices found
// by a hook's run (out is io.Discard) wait for the next run a person sees.
func connectNewAgents(out io.Writer) {
	unlock := lockAgentsSeen()
	if unlock == nil {
		return // another shmem process is connecting
	}
	defer unlock()

	f, known := loadAgentsSeen()
	now := time.Now().UTC()
	if !known {
		wired := map[string]bool{}
		for _, name := range detectConfiguredHosts() {
			wired[name] = true
		}
		for _, h := range installHosts() {
			if !h.present() {
				continue
			}
			f.Seen[h.name] = now
			if !wired[h.name] {
				f.notify(unwiredNotice(h))
			}
		}
		f.CheckedAt = now
		f.Hosts = installHostNames()
		f.deliverNotices(out)
		saveAgentsSeen(f)
		return
	}
	f.CheckedAt = now
	// Agents this release newly supports: record and suggest, don't wire.
	supported := f.knownHosts()
	for _, h := range installHosts() {
		if supported[h.name] {
			continue
		}
		if _, seen := f.Seen[h.name]; !seen && h.present() {
			f.Seen[h.name] = now
			f.notify(fmt.Sprintf("shmem: %s is now supported. To save its sessions to memory: shmem install --for %s", h.label, h.name))
		}
	}
	f.deliverNotices(out)
	fresh := freshAgents(f)
	f.Hosts = installHostNames()
	if len(fresh) == 0 {
		saveAgentsSeen(f)
		return
	}

	shmemCmd, shmemMCP := resolveBinaryPaths()
	qaChecked := false
	for _, h := range fresh {
		if h.next != nil {
			// Wiring is only half of this host's setup; the rest is a step
			// its own agent takes (Muse: creating the capture job). Wiring
			// it here would report it connected while nothing is saved.
			f.Seen[h.name] = time.Now().UTC()
			f.notify(fmt.Sprintf("shmem: found %s. To save its sessions to memory, have its agent run: shmem install --for %s", h.label, h.name))
			f.deliverNotices(out)
			saveAgentsSeen(f)
			continue
		}
		kept, err := h.connect(shmemCmd, shmemMCP)
		if err != nil {
			fmt.Fprintf(out, "shmem: found %s, but couldn't connect it: %v\nRun `shmem install` to retry.\n", h.label, err)
			if len(kept) > 0 {
				// The retry won't find these again, so this waits for a
				// reader; the failure itself is reported again.
				f.notify(fmt.Sprintf("shmem: replaced the older instructions for %s, kept in %s", h.label, strings.Join(kept, ", ")))
				f.deliverNotices(out)
			}
			continue
		}
		msg := fmt.Sprintf("shmem: connected %s, installed since setup", h.label)
		if len(kept) > 0 {
			msg += "; replaced its older instructions, kept in " + strings.Join(kept, ", ")
		}
		if hint, ok := agentConnectImports[h.name]; ok && !f.NoImport && !scope.Load().Scoped {
			before, _ := cheapFactCount()
			if quietly(importersByHint[hint]) == nil {
				if after, _ := cheapFactCount(); after > before {
					msg += fmt.Sprintf("; imported %d memories from its past sessions", after-before)
				}
			}
		}
		if !qaChecked {
			qaChecked = true
			if qasetup.Who() == qasetup.Nobody {
				if c, ok := qasetup.Adopt(); ok {
					msg += "; answering through " + c.Via
				}
			}
		}
		f.Seen[h.name] = time.Now().UTC()
		f.notify(msg + ".")
		f.deliverNotices(out)
		saveAgentsSeen(f)
	}
	saveAgentsSeen(f)
}

// unwiredNotice tells the user that h is on the machine but not saving to
// memory, and how to connect it.
func unwiredNotice(h installHost) string {
	if h.next != nil {
		return fmt.Sprintf("shmem: found %s, but it isn't saving to memory. To connect it, have its agent run: shmem install --for %s", h.label, h.name)
	}
	return fmt.Sprintf("shmem: found %s, but it isn't saving to memory. To connect it: shmem install --for %s", h.label, h.name)
}

// noticeOut is where a run outside a hook prints agent notices: stderr,
// unless stderr is the null device. Hooks start detached runs (a
// background pull, a share fetch) with stderr there; io.Discard keeps
// their notices queued for a run someone reads.
func noticeOut() io.Writer {
	if stderrIsNull() {
		return io.Discard
	}
	return os.Stderr
}

func stderrIsNull() bool {
	errInfo, err := os.Stderr.Stat()
	if err != nil {
		return false
	}
	nullInfo, err := os.Stat(os.DevNull)
	return err == nil && os.SameFile(errInfo, nullInfo)
}

// connectAgentsCmdName is the hidden command a hook spawns to connect
// agents outside its own time budget.
const connectAgentsCmdName = "connect-agents"

func newConnectAgentsCmd() *cobra.Command {
	return &cobra.Command{
		Use:    connectAgentsCmdName,
		Short:  "Connect agents installed since setup (run by hooks)",
		Hidden: true,
		Args:   cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			connectNewAgents(io.Discard)
			return nil
		},
	}
}

// maybeConnectNewAgents runs connectNewAgents before a command, unless the
// command is setup or plumbing (shell completion, connect-agents itself),
// shmem isn't set up yet, the command targets another database, or the run is an agent
// CLI answering for shmem. From a hook it checks at most daily, and hands
// the work to a detached process: a first import can outlast the hook's
// time budget.
func maybeConnectNewAgents(cmd *cobra.Command) {
	if !agentUpkeepAllowed(cmd) {
		return
	}
	if !inHookCmd(cmd) {
		connectNewAgents(noticeOut())
		return
	}

	f, known := loadAgentsSeen()
	if known && time.Since(f.CheckedAt) < hookConnectInterval {
		return
	}
	if known && len(freshAgents(f)) == 0 {
		if unlock := lockAgentsSeen(); unlock != nil {
			// Read again under the lock: another hook may have saved since.
			if f, known := loadAgentsSeen(); known {
				f.CheckedAt = time.Now().UTC()
				saveAgentsSeen(f)
			}
			unlock()
		}
		return
	}
	spawnConnectAgents()
}

// agentUpkeepAllowed reports whether a run of cmd may look after the
// user's agents before it starts: see maybeConnectNewAgents.
func agentUpkeepAllowed(cmd *cobra.Command) bool {
	// Not cmd.Hidden: the top-level `status`, `project` and `group` aliases
	// are hidden, and people type them.
	if cmd == nil || strings.HasPrefix(cmd.Name(), "__") ||
		os.Getenv("SHMEM_INCOGNITO") != "" || projects.DBPathOverride() != "" ||
		!hasExistingShmemConfig() {
		return false
	}
	switch cmd.Name() {
	case "install", "init", "uninstall", "upgrade", "help", "completion", "docs", "shmem", connectAgentsCmdName:
		return false
	}
	return true
}

// lookAfterAgents does the upkeep due before the command args name: it
// connects agents installed since setup, and brings the text install wrote
// for them up to date with this build. A request for help skips it, as an
// upgrade asks the new binary for help and drops what it prints, notices
// included.
func lookAfterAgents(root *cobra.Command, args []string) {
	target, _, err := root.Find(args)
	if err != nil || asksForHelp(args) {
		return
	}
	maybeConnectNewAgents(target)
	maybeRefreshAgentText(target)
}

// asksForHelp reports whether args hold a help flag.
func asksForHelp(args []string) bool {
	for _, a := range args {
		switch a {
		case "--":
			return false
		case "--help", "-h":
			return true
		}
	}
	return false
}

// inHookCmd reports whether cmd is a capture hook.
func inHookCmd(cmd *cobra.Command) bool {
	for c := cmd; c != nil; c = c.Parent() {
		if c.Name() == "hook" {
			return true
		}
	}
	return false
}

// spawnConnectAgents starts `shmem admin connect-agents` detached, the
// way the Stop hook starts its share scan.
var spawnConnectAgents = func() {
	exe, err := os.Executable()
	if err != nil {
		return
	}
	c := exec.Command(exe, "admin", connectAgentsCmdName)
	c.Stdout, c.Stderr, c.Stdin = nil, nil, nil
	if err := c.Start(); err != nil {
		return
	}
	c.Process.Release()
}
