package account

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// Claude Code's auto mode runs every tool call that no permissions.allow
// rule covers past a safety classifier, which judges calls one at a time
// and can refuse one memory write among several alike. With the user's
// consent, shmem allows its memory tools so they skip that review. It
// allows only reading and adding memory: deleting memory and the sharing,
// group and project tools, which publish facts or change who can read
// them, stay under review. As with the connector deny rules, shmem
// records which rules it wrote, so it removes those and never one the
// user wrote, and a rule the user removed stays removed.

// allowedMCPTools are the shmem MCP tools AllowMemoryTools allows.
var allowedMCPTools = []string{
	"ask_memory",
	"recall_memory",
	"add_memory",
	"add_memory_batch",
	"get_facts",
	"list_facts_since",
	"list_sources",
	"current_project",
	"list_projects",
	"project_info",
	"get_stats",
	"whoami",
}

// allowedCLICommands are the shmem subcommands an agent falls back to
// when the MCP tools aren't loaded.
var allowedCLICommands = []string{"ask", "query", "add"}

// MCPServerName is the name shmem install registers shmem-mcp under in
// Claude Code, which prefixes its tools' names.
const MCPServerName = "shmem"

// AllowRules are the permissions.allow rules AllowMemoryTools writes.
func AllowRules() []string {
	prefix := mcpPrefix(MCPServerName)
	rules := make([]string, 0, len(allowedMCPTools)+len(allowedCLICommands))
	for _, tool := range allowedMCPTools {
		rules = append(rules, prefix+tool)
	}
	for _, cmd := range allowedCLICommands {
		rules = append(rules, "Bash(shmem "+cmd+":*)")
	}
	return rules
}

// allowState is what shmem knows of the allow rules: the user's answer,
// and which rules it wrote to which settings file.
type allowState struct {
	Settings string   `json:"settings,omitempty"`
	Rules    []string `json:"rules,omitempty"`
	// Known are the rules the yes covered, written by shmem or already
	// there: a sync adds only a rule outside them (one a newer release
	// added), so any of them the user removes stays removed.
	Known    []string `json:"known,omitempty"`
	Accepted bool     `json:"accepted,omitempty"`
	Declined bool     `json:"declined,omitempty"`
}

func loadAllowState() allowState {
	s, _ := readAllowState()
	return s
}

// readAllowState is loadAllowState for a caller about to change the
// record: it says when the record could not be read, since a change
// saved over an empty stand-in forgets which rules shmem wrote.
func readAllowState() (allowState, error) {
	var s allowState
	err := readState(AllowRulesState, &s)
	return s, err
}

// MemoryToolsChoice is the user's recorded answer about allowing the
// memory tools in Claude Code.
type MemoryToolsChoice int

const (
	// MemoryToolsUnasked: no answer yet, and the rules aren't all there.
	MemoryToolsUnasked MemoryToolsChoice = iota
	// MemoryToolsAllowed: the user said yes, or wrote every rule themselves.
	MemoryToolsAllowed
	// MemoryToolsDeclined: the user said no.
	MemoryToolsDeclined
)

// MemoryToolsStatus reports the user's answer about allowing the memory
// tools. Settings that already allow every rule count as allowed, so
// nobody is asked about rules they wrote themselves.
func MemoryToolsStatus() MemoryToolsChoice {
	s := loadAllowState()
	switch {
	case s.Declined:
		return MemoryToolsDeclined
	case s.Accepted:
		return MemoryToolsAllowed
	}
	dir := ClaudeConfigDir()
	if dir == "" {
		return MemoryToolsUnasked
	}
	settings, err := readSettings(filepath.Join(dir, "settings.json"))
	if err != nil {
		return MemoryToolsUnasked
	}
	have := permList(settings, "allow")
	for _, rule := range AllowRules() {
		if !allowed(have, rule) {
			return MemoryToolsUnasked
		}
	}
	return MemoryToolsAllowed
}

// allowed reports whether rules allow rule, itself or through a rule
// for the whole server or the whole CLI.
func allowed(rules []string, rule string) bool {
	if slices.Contains(rules, rule) {
		return true
	}
	if strings.HasPrefix(rule, "Bash(") {
		return slices.Contains(rules, "Bash(shmem:*)") || slices.Contains(rules, "Bash(shmem *)")
	}
	return slices.Contains(rules, "mcp__"+MCPServerName) || slices.Contains(rules, mcpPrefix(MCPServerName)+"*")
}

// AllowMemoryTools records the user's yes and adds every allow rule the
// settings lack, including one the user removed before: they have just
// asked for it. It returns the rules it added.
func AllowMemoryTools() ([]string, error) {
	return syncAllow(true)
}

// SyncMemoryTools keeps an earlier yes current: it adds a rule shmem
// didn't write before (one a newer release added), but not one it wrote
// that the user has since removed. Without a yes it changes nothing.
func SyncMemoryTools() ([]string, error) {
	if !loadAllowState().Accepted {
		return nil, nil
	}
	return syncAllow(false)
}

func syncAllow(explicit bool) ([]string, error) {
	dir := ClaudeConfigDir()
	if dir == "" {
		return nil, nil
	}
	path := filepath.Join(dir, "settings.json")
	state, err := readAllowState()
	if err != nil {
		return nil, err
	}
	if state.Settings != "" && state.Settings != path {
		// The config dir moved since: take the rules out of the old
		// file, then write them to the new one.
		if err := removeAllowRules(state); err != nil {
			return nil, err
		}
		state.Rules = nil
		explicit = true
	}
	settings, err := readSettings(path)
	if err != nil {
		return nil, err
	}
	allow := permList(settings, "allow")
	before := allowState{Settings: state.Settings, Rules: slices.Clone(state.Rules), Known: slices.Clone(state.Known), Accepted: state.Accepted}
	var added []string
	for _, rule := range AllowRules() {
		known := slices.Contains(state.Known, rule)
		if !known {
			state.Known = append(state.Known, rule)
		}
		if allowed(allow, rule) {
			continue
		}
		if !explicit && known {
			continue // covered at the yes, removed by the user since
		}
		allow = append(allow, rule)
		added = append(added, rule)
		if !slices.Contains(state.Rules, rule) {
			state.Rules = append(state.Rules, rule)
		}
	}
	state.Settings, state.Accepted, state.Declined = path, true, false
	// Record before writing settings: a crash between the two leaves a
	// record of a rule that isn't there, which removal tolerates, never
	// a rule shmem wrote but forgot.
	if err := writeState(AllowRulesState, state); err != nil {
		return nil, err
	}
	if len(added) == 0 {
		return nil, nil
	}
	setPermList(settings, "allow", allow)
	if err := writeSettings(path, settings); err != nil {
		_ = writeState(AllowRulesState, before)
		return nil, err
	}
	return added, nil
}

// DeclineMemoryTools records the user's no and removes every allow rule
// shmem wrote, leaving every other rule and setting as it is. It returns
// the rules it removed.
func DeclineMemoryTools() ([]string, error) {
	state, err := readAllowState()
	if err != nil {
		return nil, err
	}
	removed, err := removedRules(state)
	if err != nil {
		return nil, err
	}
	if err := removeAllowRules(state); err != nil {
		return nil, err
	}
	return removed, writeState(AllowRulesState, allowState{Declined: true})
}

// removedRules lists the recorded rules still in the settings file.
func removedRules(state allowState) ([]string, error) {
	if len(state.Rules) == 0 {
		return nil, nil
	}
	settings, err := readSettings(state.Settings)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, rule := range permList(settings, "allow") {
		if slices.Contains(state.Rules, rule) {
			out = append(out, rule)
		}
	}
	return out, nil
}

func removeAllowRules(state allowState) error {
	if len(state.Rules) == 0 || state.Settings == "" {
		return nil
	}
	if _, err := os.Stat(state.Settings); os.IsNotExist(err) {
		return nil
	}
	settings, err := readSettings(state.Settings)
	if err != nil {
		return err
	}
	allow := permList(settings, "allow")
	kept := allow[:0:0]
	for _, rule := range allow {
		if !slices.Contains(state.Rules, rule) {
			kept = append(kept, rule)
		}
	}
	if len(kept) == len(allow) {
		return nil
	}
	setPermList(settings, "allow", kept)
	return writeSettings(state.Settings, settings)
}
