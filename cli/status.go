package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/second-moment-ai/shmem/internal/account"
	"github.com/second-moment-ai/shmem/internal/config"
	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/loginflow"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/remotedb"
	"github.com/second-moment-ai/shmem/internal/remotes"
	"github.com/second-moment-ai/shmem/internal/scope"
	"github.com/second-moment-ai/shmem/internal/staleservers"
	"github.com/second-moment-ai/shmem/internal/sync"
	"github.com/second-moment-ai/shmem/internal/update"
)

func newStatusCmd() *cobra.Command {
	return statusCmd(false)
}

// newPlainStatusCmd is the top-level `shmem status`: where things stand,
// in plain words, with `shmem admin status`'s diagnostic view under -v.
func newPlainStatusCmd() *cobra.Command {
	return statusCmd(true)
}

func statusCmd(plain bool) *cobra.Command {
	var jsonOut bool
	var noProbe bool
	cmd := &cobra.Command{
		Use:   "status",
		Short: "Show memory status and verify setup",
		Long: `Reports what shmem has stored and whether it can actually answer.

The QA line verifies the configured model against the provider's live
model list, not just that an API key is present — a retired or misspelled
model is the failure that breaks reads while leaving writes working.

  --no-probe   skip the network check (offline, or when you want it fast)`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if jsonOut {
				return emitStatusJSON(cmd.Root().Version, !noProbe)
			}
			if plain && !globalFlags.Verbose {
				return runPlainStatus(cmd.Root().Version, !noProbe)
			}
			return runStatus(cmd.Root().Version, !noProbe)
		},
	}
	if plain {
		cmd.Long = `Says where things stand: whether agents are connected, how much memory
this machine holds, what answers questions, and where it stands with a
shmem account.

  -v           the full diagnostic view (shmem admin status)
  --no-probe   skip the network checks (offline, or when you want it fast)`
	}
	cmd.Flags().BoolVar(&jsonOut, "json", false, "Emit a machine-readable JSON probe (used by the install manifest's Step 0)")
	cmd.Flags().BoolVar(&noProbe, "no-probe", false, "Skip the live provider/model verification (no network calls)")
	return cmd
}

func runStatus(version string, probe bool) error {
	// Unified-memory model: status reports on the unified DB and the
	// project tag that would be applied to writes from the current cwd.
	dbPath := projects.GetActiveDBPath()
	projectTag := projects.ResolveProjectTag()

	fmt.Printf("DB path:    %s\n", dbPath)
	if sc := scope.Load(); sc.Scoped {
		cwd, _ := os.Getwd()
		if name, ok := sc.Match(cwd); ok {
			fmt.Printf("Write tag:  %s  (scoped mode: this folder is on the project list)\n", name)
		} else {
			fmt.Printf("Write tag:  none  (scoped mode: nothing is saved from this folder; shmem init adds it)\n")
		}
		for _, l := range scopeLines(sc) {
			fmt.Printf("Scope:      %s\n", strings.TrimSpace(l))
		}
	} else {
		fmt.Printf("Write tag:  %s  (project tag stamped on new writes from this cwd)\n", projectTag)
	}

	// Open DB (read-only, mock LLM is fine)
	memDB, err := db.Open(dbPath, llm.NewMockLLM(), nil)
	if err != nil {
		fmt.Printf("Database: error (%v)\n", err)
		return nil
	}
	defer memDB.Close()

	stats, err := memDB.Stats()
	if err != nil {
		fmt.Printf("Stats: error (%v)\n", err)
		return nil
	}

	fmt.Printf("Facts:   %d\n", stats.FactCount)
	if line := sync.HistoryStatusLine(""); line != "" {
		fmt.Printf("         %s\n", line)
	}

	// Legacy-state notice — see legacyDirsNotice for why neither branch
	// tells the user the old directories are safe to remove.
	defer func() {
		if n := legacyDirsNotice(stats.FactCount); n != "" {
			fmt.Println()
			fmt.Println(n)
		}
	}()

	// A space someone stopped sharing takes its facts with it, usually
	// during a background sweep, so say so where the count is shown.
	defer func() {
		if n := sync.LostSpaceNotice(time.Now()); n != "" {
			fmt.Println()
			fmt.Println(n)
		}
	}()

	// Source breakdown
	if len(stats.SourceCounts) > 0 {
		parts := []string{}
		for src, count := range stats.SourceCounts {
			parts = append(parts, fmt.Sprintf("%s=%d", src, count))
		}
		fmt.Printf("Sources: %s\n", joinParts(parts))
	}

	// Last fact timestamp
	if stats.FactCount > 0 {
		lastFact := getLastFactTime(memDB)
		if !lastFact.IsZero() {
			ago := time.Since(lastFact)
			fmt.Printf("Last:    %s (%s ago)\n", lastFact.Local().Format("2006-01-02 15:04"), formatDuration(ago))
		}
	}

	// Weekly use (WAW): weeks in which memory was read, by ask or search.
	// Capture and imports don't count, so a fresh install reads none.
	activeWeeks, err := memDB.Store.ActiveWeeks(4)
	if err == nil {
		fmt.Printf("Used:    %s\n", usageLine(activeWeeks))
	}

	// QA LLM provider + model.
	//
	// The model half is the load-bearing part. Reporting only "API key
	// configured" is what let a user's retired model print a green
	// status page while every read 404'd, so when probing is on we ask
	// the provider whether it still serves the configured model.
	//
	// With nothing configured, say so rather than naming the Ollama
	// default that ask no longer falls back to.
	var health modelHealth
	noLLM := false
	switch {
	case llm.QAProviderAvailable():
		qaProvider, qaModel := resolveQAProviderModel()
		providerLabel := qaProvider
		if qaModel != "" {
			providerLabel += "/" + qaModel
		}
		fmt.Printf("QA LLM:  %s", providerLabel)
		if probe {
			health = checkModelHealth(llm.RoleQA, qaProvider, qaModel)
			fmt.Printf(" (%s)", health.Summary)
		} else if qaStatus := checkQAProvider(qaProvider); qaStatus != "" {
			fmt.Printf(" (%s — model not verified, --no-probe)", qaStatus)
		}
		fmt.Println()
		if llm.QAIsLocal() {
			fmt.Printf("         ! %s.\n", llm.LocalQANote)
			fmt.Printf("         %s\n", llm.LocalQAAdvice(tildePath(config.EnvFilePath())))
		}
	case remotedb.HasDefaultRemote():
		fmt.Println("QA LLM:  none on this machine; ask answers through your remote")
	default:
		noLLM = true
		fmt.Println("QA LLM:  none found")
		fmt.Println()
		fmt.Println(llm.NoQAProviderHelp(tildePath(config.EnvFilePath())))
		fmt.Println()
	}

	// A dead model is the difference between "configured" and "works",
	// so print the full remediation rather than making the user go
	// hunting for it.
	if health.Broken() && health.Advice != "" {
		fmt.Println()
		fmt.Println(health.Advice)
	}

	// Embedding index — on by default, so it must never be silent: users
	// have read a missing index as a broken install, and a provider without
	// an embeddings API makes a configured model unreachable without
	// SHMEM_EMBED_PROVIDER (#374). Nor may "on" be a guess: an embedder
	// that fails to load, or a model still downloading, is swallowed at
	// recall time, which then runs keyword-only, so status is the one place
	// it shows, along with how much of the store is embedded.
	fmt.Printf("Embeds:  %s\n", embedStatusLine(memDB.Store, stats.FactCount, probe))

	// Where this machine stands with an account, from local state.
	printAccountLines(os.Stdout, account.Load(), time.Now())

	// Binary staleness. Agent-driven machines have sat five releases
	// behind without anyone noticing (#389); status is the diagnostic
	// surface, so it must say where the binary stands.
	fmt.Printf("Update:  %s\n", updateStatusLine(version, probe))
	if line := staleRestartLine(time.Now()); line != "" {
		fmt.Printf("         %s\n", line)
	}
	printNoticeLines(os.Stdout, version)

	// Capture failures an integration recorded because its host shows
	// plugins' errors nowhere (OpenCode 2.x).
	if line := hookFailuresLine(projects.GetShmemRoot(), time.Now()); line != "" {
		fmt.Printf("Capture: %s\n", line)
	}

	fmt.Printf("Status line: %s\n", statusLineStatus())

	// Env file
	envPath := config.EnvFilePath()
	if _, err := os.Stat(envPath); err == nil {
		fmt.Printf("Config:  %s\n", envPath)
	}

	// Check hooks
	cwd, _ := os.Getwd()
	hooksOk := checkHooks(cwd)
	mcpOk := checkMCP(cwd)

	fmt.Println()

	// "Setup: OK" is a claim that shmem works, and it must not outrank
	// what we just learned about the model. Writes keep working when the
	// QA model is dead — reads don't — so a verified-dead model demotes
	// the verdict to DEGRADED regardless of how well hooks and MCP are
	// wired. Anything less makes the summary line actively misleading,
	// which is the complaint that started this.
	if health.Broken() {
		fmt.Println("Setup: DEGRADED — writes work, reads will fail (QA model unavailable)")
		fmt.Println("\nFix the model above, then re-run 'shmem admin status'.")
		return nil
	}

	connected := connectedAgents(hooksOk, mcpOk)
	switch {
	case len(connected) > 0 && noLLM:
		fmt.Printf("Setup: capturing from %s; answers need an LLM (see above)\n", strings.Join(connected, ", "))
	case len(connected) > 0:
		fmt.Printf("Setup: OK — capturing from %s\n", strings.Join(connected, ", "))
	case mcpOk:
		fmt.Println("Setup: Claude Code has the MCP server, but no capture hooks")
		fmt.Println("\nRun 'shmem install' to add them.")
	default:
		fmt.Println("Setup: no agent connected")
		fmt.Println("\nInstall Claude Code, Codex, GitHub Copilot CLI, Antigravity or OpenCode, then run 'shmem install' (from Muse: 'shmem install --for muse').")
	}

	return nil
}

// runPlainStatus is `shmem status`: setup, memory, the answering model
// and the account, in plain words. Paths, project tags and per-source
// counts are in runStatus (shmem admin status, or shmem status -v).
func runPlainStatus(version string, probe bool) error {
	cwd, _ := os.Getwd()
	hooksOk := checkHooks(cwd)
	mcpOk := checkMCP(cwd)

	// The model is probed first: a dead one demotes the Setup verdict.
	var health modelHealth
	var qaLine []string
	noLLM := false
	switch {
	case llm.QAProviderAvailable():
		qaProvider, qaModel := resolveQAProviderModel()
		label := qaProvider
		if qaModel != "" {
			label += " (" + qaModel + ")"
		}
		if probe {
			health = checkModelHealth(llm.RoleQA, qaProvider, qaModel)
			if health.Status != "ok" && health.Status != "skipped" {
				label += " · " + health.Summary
			}
		} else if st := checkQAProvider(qaProvider); strings.HasPrefix(st, "NO") {
			label += " · " + st
		}
		qaLine = append(qaLine, label)
		if llm.QAIsLocal() {
			qaLine = append(qaLine, "! "+llm.LocalQANote+".", llm.LocalQAAdvice(tildePath(config.EnvFilePath())))
		}
	case remotedb.HasDefaultRemote():
		qaLine = append(qaLine, "none on this machine; your shmem account answers")
	default:
		noLLM = true
		qaLine = append(qaLine, "none found")
	}

	connected := connectedAgents(hooksOk, mcpOk)
	var setup, setupHelp string
	switch {
	case health.Broken():
		setup = "DEGRADED · memory is saved, but questions can't be answered (see QA LLM)"
	case len(connected) > 0 && noLLM:
		setup = "capturing from " + strings.Join(connected, ", ") + "; answers need an LLM"
	case len(connected) > 0:
		setup = "OK · capturing from " + strings.Join(connected, ", ")
	case mcpOk:
		setup = "Claude Code has the MCP server, but no capture hooks"
		setupHelp = "Run 'shmem install' to add them."
	default:
		setup = "no agent connected"
		setupHelp = "Install Claude Code, Codex, GitHub Copilot CLI, Antigravity or OpenCode, then run 'shmem install' (from Muse: 'shmem install --for muse')."
	}
	fmt.Printf("%-9s%s\n", "Setup:", setup)
	if sc := scope.Load(); sc.Scoped {
		for i, l := range scopeLines(sc) {
			label := "Scope:"
			if i > 0 {
				label = ""
			}
			fmt.Printf("%-9s%s\n", label, strings.TrimSpace(l))
		}
	}

	memDB, err := db.Open(projects.GetActiveDBPath(), llm.NewMockLLM(), nil)
	if err != nil {
		fmt.Printf("%-9s%s\n", "Memory:", fmt.Sprintf("can't be read (%v)", err))
		return nil
	}
	defer memDB.Close()
	// Memories only: share and delete events are bookkeeping, and the
	// dashboard's counts (Stats) leave them out too.
	bySource, err := memDB.Store.Stats("")
	if err != nil {
		fmt.Printf("%-9s%s\n", "Memory:", fmt.Sprintf("can't be read (%v)", err))
		return nil
	}
	n := 0
	for _, c := range bySource {
		n += c
	}
	fmt.Printf("%-9s%s\n", "Memory:", memoryLine(n, earliestFactTime(memDB), time.Now()))

	for i, l := range qaLine {
		label := "QA LLM:"
		if i > 0 {
			label = ""
		}
		fmt.Printf("%-9s%s\n", label, l)
	}

	for i, l := range plainEmbedLines(checkedEmbedHealth(probe)) {
		label := "Embeds:"
		if i > 0 {
			label = ""
		}
		fmt.Printf("%-9s%s\n", label, l)
	}

	printAccountLines(os.Stdout, account.Load(), time.Now())

	if u := updateStatusLine(version, probe); strings.Contains(u, "available") {
		fmt.Printf("%-9s%s\n", "Update:", u)
	}
	printNoticeLines(os.Stdout, version)

	if health.Broken() && health.Advice != "" {
		fmt.Println()
		fmt.Println(health.Advice)
	}
	if noLLM {
		fmt.Println()
		fmt.Println(llm.NoQAProviderHelp(tildePath(config.EnvFilePath())))
	}
	if setupHelp != "" {
		fmt.Println()
		fmt.Println(setupHelp)
	}
	if notice := sync.LostSpaceNotice(time.Now()); notice != "" {
		fmt.Println()
		fmt.Println(notice)
	}
	if notice := legacyDirsNotice(n); notice != "" {
		fmt.Println()
		fmt.Println(notice)
	}
	fmt.Println()
	fmt.Println(dim("More detail: shmem status -v"))
	return nil
}

// memoryLine is the Memory: line: how many memories this machine holds
// and since when, e.g. "24,779 memories · since Mar 3".
func memoryLine(n int, since, now time.Time) string {
	switch n {
	case 0:
		return "none yet · saved as you work with your agents"
	case 1:
		return "1 memory" + sinceDate(since, now)
	}
	return sync.FormatCount(n) + " memories" + sinceDate(since, now)
}

func sinceDate(t, now time.Time) string {
	if t.IsZero() {
		return ""
	}
	t = t.Local()
	if t.Year() == now.Local().Year() {
		return " · since " + t.Format("Jan 2")
	}
	return " · since " + t.Format("Jan 2, 2006")
}

// earliestFactTime is when the oldest memory was made, zero if none.
func earliestFactTime(memDB *db.MemoryDB) time.Time {
	_, times, err := memDB.Store.AllTimestamps()
	if err != nil {
		return time.Time{}
	}
	var first time.Time
	for _, t := range times {
		if !t.IsZero() && (first.IsZero() || t.Before(first)) {
			first = t
		}
	}
	return first
}

// connectedAgents names the agents whose config carries shmem's capture
// wiring, as `shmem install` writes it. Claude Code's comes from
// checkHooks, which also covers project-level settings.
func connectedAgents(claudeHooks, claudeMCP bool) []string {
	var out []string
	switch {
	case claudeHooks && claudeMCP:
		out = append(out, "Claude Code (hooks and MCP server)")
	case claudeHooks:
		out = append(out, "Claude Code")
	}
	if dir, err := codexHomeDir(); err == nil && fileMentions(filepath.Join(dir, "hooks.json"), "shmem hook") {
		out = append(out, "Codex")
	}
	if path := copilotHooksPath(); path != "" && fileMentions(path, "shmem hook") {
		out = append(out, "GitHub Copilot CLI")
	}
	if dir := antigravityConfigDir(); dir != "" && fileMentions(filepath.Join(dir, "hooks.json"), "shmem hook") {
		out = append(out, "Antigravity")
	}
	if dir := geminiConfigDir(); dir != "" && fileMentions(filepath.Join(dir, "settings.json"), "shmem hook") {
		out = append(out, "Gemini CLI")
	}
	if dir := openCodeConfigDir(); dir != "" && fileMentions(filepath.Join(dir, "opencode.json"), "shmem") {
		out = append(out, "OpenCode")
	}
	if museConfigured() {
		out = append(out, "Muse")
	}
	return out
}

func fileMentions(path, needle string) bool {
	data, err := os.ReadFile(path)
	return err == nil && strings.Contains(string(data), needle)
}

// detectProvider infers the provider from available API keys when no explicit
// SHMEM_QA_PROVIDER is set, falling back to ollama as the runtime does. It
// shares autodetectProvider with config show so the two can't disagree.
func detectProvider() string {
	if p := autodetectProvider(); p != "" {
		return p
	}
	return "ollama"
}

func checkQAProvider(provider string) string {
	switch provider {
	case "anthropic":
		if os.Getenv("SHMEM_ANTHROPIC_KEY") != "" || os.Getenv("ANTHROPIC_API_KEY") != "" {
			return "API key configured"
		}
		return "NO API KEY — run 'shmem install' or add ANTHROPIC_API_KEY to ~/.shmem/.env"
	case "openai":
		if os.Getenv("SHMEM_OPENAI_API_KEY") != "" || os.Getenv("OPENAI_API_KEY") != "" {
			return "API key configured"
		}
		return "NO API KEY — set SHMEM_OPENAI_API_KEY or OPENAI_API_KEY"
	case "gemini":
		if os.Getenv("SHMEM_GEMINI_API_KEY") != "" || os.Getenv("GEMINI_API_KEY") != "" {
			return "API key configured"
		}
		return "NO API KEY — set SHMEM_GEMINI_API_KEY or GEMINI_API_KEY"
	case "openrouter":
		if os.Getenv("SHMEM_OPENROUTER_API_KEY") != "" || os.Getenv("OPENROUTER_API_KEY") != "" {
			return "API key configured"
		}
		return "NO API KEY — set SHMEM_OPENROUTER_API_KEY or OPENROUTER_API_KEY"
	case "ollama", "":
		baseURL := os.Getenv("SHMEM_OLLAMA_URL")
		if baseURL == "" {
			baseURL = "http://localhost:11434"
		}
		client := &http.Client{Timeout: 2 * time.Second}
		resp, err := client.Get(baseURL + "/api/tags")
		if err != nil {
			return "NOT REACHABLE — is Ollama running? Try: ollama serve"
		}
		resp.Body.Close()
		return "OK"
	case "mock":
		return "keyword-only, no synthesis"
	}
	return ""
}

// checkHooks reports whether Claude Code hooks that invoke shmem apply to
// sessions launched at cwd. Claude Code loads project settings from the
// launch directory only — a parent .claude/settings.json does NOT apply in a
// subdirectory (verified empirically on Claude Code 2.1.241) — plus the
// user-level ~/.claude/settings.json, so check exactly those scopes. The
// user-level check matters: hooks installed via `shmem init --global` used
// to yield a false "hooks are missing" here, whose remediation advice
// (`shmem init`) would stack a second, duplicate-saving hook set on top of
// the working one.
func checkHooks(cwd string) bool {
	if hasShmemHooks(filepath.Join(cwd, ".claude", "settings.json")) ||
		hasShmemHooks(filepath.Join(cwd, ".claude", "settings.local.json")) {
		return true
	}
	dir := claudeConfigDir()
	if dir == "" {
		return false
	}
	return hasShmemHooks(filepath.Join(dir, "settings.json"))
}

func hasShmemHooks(path string) bool {
	data, err := os.ReadFile(path)
	return err == nil && strings.Contains(string(data), "shmem hook")
}

// checkMCP reports whether a Claude Code session launched at cwd gets an MCP
// server. It walks up from cwd because a project-root .mcp.json applies to
// Claude Code sessions in every subdirectory (unlike .claude/settings.json;
// verified empirically on Claude Code 2.1.241). Servers added with
// `claude mcp add` live in ~/.claude.json instead — at user scope for every
// session, or at local scope for one launch directory — and count too, so a
// working setup is not reported as "no MCP server".
func checkMCP(cwd string) bool {
	for dir := cwd; ; dir = filepath.Dir(dir) {
		if _, err := os.Stat(filepath.Join(dir, ".mcp.json")); err == nil {
			return true
		}
		if filepath.Dir(dir) == dir {
			break
		}
	}
	return hasClaudeJSONShmemMCP(cwd)
}

// claudeMCPServer is the subset of a Claude Code MCP server entry needed to
// tell whether it is shmem: a stdio server runs a command, an HTTP/SSE server
// has a URL.
type claudeMCPServer struct {
	Command string `json:"command"`
	URL     string `json:"url"`
}

// maxClaudeJSONSize bounds the ~/.claude.json read. Claude Code keeps
// per-project history in that file and it grows without limit; past this
// size status skips it (reporting no server from it) rather than parse it.
const maxClaudeJSONSize = 32 << 20

// hasClaudeJSONShmemMCP reports whether ~/.claude.json configures a shmem MCP
// server that applies at cwd: a user-scope server, or a local-scope one keyed
// by cwd. Unlike .mcp.json, this file holds every server the user has added,
// so only a shmem server counts: one that runs shmem-mcp, or whose URL is a
// configured shmem remote.
func hasClaudeJSONShmemMCP(cwd string) bool {
	path := claudeJSONPath()
	if path == "" {
		return false
	}
	if fi, err := os.Stat(path); err != nil || fi.Size() > maxClaudeJSONSize {
		return false
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	var cfg struct {
		MCPServers map[string]claudeMCPServer `json:"mcpServers"`
		Projects   map[string]struct {
			MCPServers map[string]claudeMCPServer `json:"mcpServers"`
		} `json:"projects"`
	}
	if json.Unmarshal(data, &cfg) != nil {
		return false
	}
	var remoteURLs []string
	if store, err := remotes.Load(); err == nil {
		for _, r := range store.List() {
			remoteURLs = append(remoteURLs, strings.TrimRight(r.URL, "/"))
		}
	}
	isShmem := func(s claudeMCPServer) bool {
		base := strings.TrimSuffix(strings.ToLower(filepath.Base(s.Command)), ".exe")
		if s.Command != "" && base == "shmem-mcp" {
			return true
		}
		url := strings.TrimRight(s.URL, "/")
		return url != "" && slices.Contains(remoteURLs, url)
	}
	for _, s := range cfg.MCPServers {
		if isShmem(s) {
			return true
		}
	}
	for _, s := range cfg.Projects[cwd].MCPServers {
		if isShmem(s) {
			return true
		}
	}
	return false
}

// usageLine describes how many of the last 4 weeks had an ask or search.
// ActiveWeeks counts calendar weeks over 28 days, which can touch 5 of
// them, so 4 is the most it reports.
func usageLine(activeWeeks int) string {
	activeWeeks = min(activeWeeks, 4)
	if activeWeeks == 0 {
		return "no asks or searches in the last 4 weeks"
	}
	return fmt.Sprintf("asked or searched in %d of the last 4 weeks", activeWeeks)
}

func getLastFactTime(memDB *db.MemoryDB) time.Time {
	// Get all facts and find the latest timestamp
	facts, err := memDB.Store.All()
	if err != nil || len(facts) == 0 {
		return time.Time{}
	}
	latest := facts[0].Timestamp
	for _, f := range facts[1:] {
		if f.Timestamp.After(latest) {
			latest = f.Timestamp
		}
	}
	return latest
}

func formatDuration(d time.Duration) string {
	if d < time.Minute {
		return fmt.Sprintf("%ds", int(d.Seconds()))
	}
	if d < time.Hour {
		return fmt.Sprintf("%dm", int(d.Minutes()))
	}
	if d < 24*time.Hour {
		return fmt.Sprintf("%dh", int(d.Hours()))
	}
	return fmt.Sprintf("%dd", int(d.Hours()/24))
}

func joinParts(parts []string) string {
	if len(parts) == 0 {
		return ""
	}
	result := parts[0]
	for _, p := range parts[1:] {
		result += ", " + p
	}
	return result
}

// vectorCounter is the slice of the fact store embedStatusLine needs.
type vectorCounter interface {
	CountVectors(model string) (int, error)
}

// embedStatusLine summarizes the embedding index's state for status output.
// With probe on, it embeds one string, which loads the model (a potion model
// that is not downloaded yet is reported as such, not probed): that is the
// failure this line exists to show.
func embedStatusLine(vs vectorCounter, factCount int, probe bool) string {
	return embedStatusLineFor(llm.EmbedConfigFromEnv(), vs, factCount, probe)
}

func embedStatusLineFor(cfg llm.EmbedConfig, vs vectorCounter, factCount int, probe bool) string {
	switch {
	case cfg.Off && cfg.Misconfigured:
		return fmt.Sprintf("misconfigured — %s; %s", cfg.Reason, llm.KeywordOnly)
	case cfg.Off:
		return fmt.Sprintf("off (%s)", cfg.Reason)
	case !llm.EmbedProviderSupported(cfg.Provider):
		// The health's problem names an inferred provider's source.
		h := llm.EmbedHealthFor(cfg)
		return fmt.Sprintf("unavailable — %s; set SHMEM_EMBED_PROVIDER=potion, ollama or openai; %s", h.Problem, llm.KeywordOnly)
	}

	label := cfg.Label()
	if cfg.Default {
		label += ", default"
	}
	// info is the remark on a working embedder (an inferred provider), for
	// the lines that say it works.
	info := ""
	if i := llm.EmbedHealthFor(cfg).Info; i != "" {
		info = ". " + i
	}
	broken := func(h llm.EmbedHealth) string {
		line := fmt.Sprintf("broken (%s) — %s; %s", label, h.Problem, llm.KeywordOnly)
		if h.Fix != "" {
			line += ". " + h.Fix
		}
		return line
	}
	e := llm.EmbedderFromEnv()
	if e == nil {
		return broken(llm.EmbedHealthFor(cfg))
	}

	coverage, backlog := "vector count unavailable", ""
	if n, err := vs.CountVectors(e.ModelID()); err == nil {
		coverage = fmt.Sprintf("%d/%d facts embedded", n, factCount)
		if factCount > 0 && n < factCount {
			coverage += fmt.Sprintf(" (%d%%)", n*100/factCount)
			backlog = ". Each recall embeds more of the rest (up to half a second's worth); `shmem admin embed` does it all now"
		}
	}

	if !llm.EmbedderReady(e) {
		state := "on"
		if llm.EmbedHealthFor(cfg).Level == llm.EmbedWarn {
			state = "broken"
		}
		from := "from huggingface.co"
		if llm.IsDefaultPotionModel(cfg.Model) {
			from = "~125 MB " + from
		}
		return fmt.Sprintf("%s (%s) — model not downloaded yet (%s; %s); recall is keyword-only until then; %s", state, label, from, modelFetchState(e, time.Now()), coverage)
	}
	local := strings.EqualFold(cfg.Provider, "potion")
	if !probe {
		if local {
			return fmt.Sprintf("on (%s) — %s%s%s", label, coverage, backlog, info)
		}
		// Nothing was asked of the server, so say no more than that it is
		// configured.
		return fmt.Sprintf("configured (%s) — %s; not checked (--no-probe)%s%s", label, coverage, backlog, info)
	}
	probed, err := probeEmbedder(e, embedProbeTimeout)
	if !probed {
		// No answer is not a failure: a slow link can outlast the probe.
		// Like modelHealth, unverified must never render as broken; but a
		// server that never answers makes every recall wait, so say so.
		return fmt.Sprintf("not verified (%s) — %s; no answer within %s. If it stays like this, each recall waits up to %s per embedding call before falling back to keyword search%s",
			label, coverage, embedProbeTimeout, llm.EmbedHTTPTimeout, backlog)
	}
	llm.RecordEmbedResult(e.ModelID(), err)
	if err != nil {
		return broken(llm.EmbedHealthFor(cfg))
	}
	return fmt.Sprintf("on (%s) — %s%s%s", label, coverage, backlog, info)
}

// embedProbeTimeout is how long status waits for the embedder to answer;
// a variable so tests can shorten it.
var embedProbeTimeout = modelProbeTimeout

// modelFetchState says how a missing model will arrive, or why it won't.
func modelFetchState(e llm.Embedder, now time.Time) string {
	switch {
	case !llm.AutoFetchAllowed():
		return "background download is off (SHMEM_EMBED_DOWNLOAD); run `shmem admin embed`, or put the model files under GO_POTION_HOME and the next recall loads them"
	case !llm.PotionCacheWritable():
		return "the model cache is not writable, so it can't download; set GO_POTION_HOME to a writable directory, then run `shmem admin embed`"
	}
	if p, ok := e.(interface{ Model() string }); ok {
		if at, retry := llm.LastFetchAttempt(p.Model()); !at.IsZero() && now.Sub(at) < retry {
			return fmt.Sprintf("a background download started %s ago and hasn't finished — it may still be running, or it failed (offline?); it is retried %d minutes after it started, or run `shmem admin embed` to see why",
				now.Sub(at).Round(time.Second), int(retry.Minutes()))
		}
	}
	return "it downloads in the background on the next recall, or run `shmem admin embed`"
}

// probeEmbedder is llm.ProbeEmbedder (see there).
func probeEmbedder(e llm.Embedder, timeout time.Duration) (probed bool, err error) {
	return llm.ProbeEmbedder(e, timeout)
}

// updateStatusLine renders the Update: line for runStatus. Cache first
// (the background check's state file — free, no network); a live fetch
// only when probing is on, nothing is cached yet, and the user hasn't
// opted out of phoning home. currentVersion is the root command's
// build-tagged version (e.g. "0.2.35 (b0bda2e)").
func updateStatusLine(currentVersion string, probe bool) string {
	display := strings.Fields(currentVersion)[0]
	if !strings.HasPrefix(display, "v") {
		display = "v" + display
	}
	if display == "vdev" || currentVersion == "" {
		return "dev build (upgrade check skipped)"
	}

	latest, behind := update.CachedStatus(display)
	if latest == "" {
		if !probe {
			return fmt.Sprintf("%s — latest not checked (--no-probe)", display)
		}
		if !update.Allowed() {
			return fmt.Sprintf("%s — latest unknown (update check disabled)", display)
		}
		fetched, err := update.FetchLatestVersion()
		if err != nil {
			return fmt.Sprintf("%s — latest unknown (releases API unreachable)", display)
		}
		// Cache the answer so one probe heals an empty or torn cache
		// for the nudge and the MCP get_stats notice too.
		update.RecordCheck(fetched)
		latest = fetched
		behind = update.CompareVersions(display, latest) < 0
	}
	if behind {
		return fmt.Sprintf("%s installed, %s available — run 'shmem upgrade'", display, latest)
	}
	return fmt.Sprintf("%s (latest)", display)
}

// printNoticeLines prints a Notice: line for each operator notice that
// applies to this binary (see internal/notice), from the update check's
// cache. Status lists them all, every time: it is where a user looks.
func printNoticeLines(w io.Writer, currentVersion string) {
	for _, n := range update.ActiveNotices(currentVersion) {
		fmt.Fprintf(w, "%-9s%s\n", "Notice:", n.Format())
	}
}

// printAccountLines prints the Account: line, its details indented
// under it.
func printAccountLines(w io.Writer, st account.Status, now time.Time) {
	for i, l := range st.Lines(now) {
		label := "Account:"
		if i > 0 {
			label = ""
		}
		fmt.Fprintf(w, "%-9s%s\n", label, l)
	}
	if n := loginflow.PendingChoiceNotice("shmem login"); n != "" {
		fmt.Fprintf(w, "%-9s%s\n", "", n)
	}
}

// staleRestartLine reports agent servers restarted after the last upgrade
// because they were stuck on the old binary (see internal/staleservers),
// for a day after it happened: a session that briefly lost a tool call
// then has an explanation.
func staleRestartLine(now time.Time) string {
	st, ok := staleservers.LastRun()
	if !ok || st.Restarted == 0 || now.Sub(st.At) > 24*time.Hour {
		return ""
	}
	servers := "servers"
	if st.Restarted == 1 {
		servers = "server"
	}
	return fmt.Sprintf("restarted %d Claude Code shmem %s left on the old binary by the upgrade to v%s (%s)",
		st.Restarted, servers, strings.TrimPrefix(st.Version, "v"), st.At.Local().Format("2006-01-02 15:04"))
}
