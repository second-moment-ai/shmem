// Package readfact decides which captured facts are reads: an agent asking
// shmem for memory. It holds the one rule every capture path applies (the
// capture hook for MCP tool calls and shell commands, and the gateway), and
// the label the rule puts on the facts it matches.
//
// # The rule
//
// A read is stored like any other capture, labelled kind=read. It is
// never skipped. Recall and ask leave out facts labelled kind=read unless
// the caller's metadata filter names kind (metadata {"kind": "read"} for
// the reads), so a read never competes with the facts it was answered
// from.
//
// Why: stored unlabelled, reads rank highly for later questions on the same
// topic, and recall answers "the user asked about X" or returns an answer
// frozen at capture time instead of the facts about X (corpus
// self-pollution). Skipping them avoids that but loses the record of what
// was asked and what shmem answered. Labelled, they stay out of the way and
// remain answerable on purpose: "when did I last ask about X?".
//
// # Which shell commands are reads
//
// A shell command is a read when either of two tests says so:
//
//   - The capture hook claimed a read for the call. Every `shmem ask` and
//     `shmem query` writes a row about itself to the usage log, whatever
//     ran it (a script, a function, a make target, another program, a
//     second line of the command), and Claude Code's Bash PostToolUse hook
//     claims the row for the call that made it (usage.ClaimCLIReads), so
//     the call's capture is a read and carries the read's tool and query.
//   - The command text runs one, by the parser here (IsReadCapture,
//     IsTypedRead): the only test where the usage log has no row (usage
//     recording off, SHMEM_USAGE=off), for shell tools other than Claude
//     Code's Bash, and for facts written without a hook (imports, sync,
//     the store's one-time relabel).
//
// The claim is best effort (usage.JoinCLIRead and usage.ClaimCLIReads
// have the matching). A call whose command names a read takes the read
// with that question's hash; one whose question the shell computes takes
// the read only when it is the lone unclaimed one of its session and
// directory in the last few minutes. A call whose command names no read
// takes that lone read only when the read took the call's session from
// its own environment, as one run by the agent's shell does (not one
// whose session was guessed from the directory, such as a `shmem ask` the
// user ran in a terminal there), and started after the session's previous
// hook ran. When two
// calls run at once and the one that made no read finishes first, it can
// still take the other's. The parser alone also labels a command that
// names a read but makes none (`shmem ask --help`).
// The hook records both answers for each Bash call in hook_runs.shell_read.
//
// A read captured from Claude Code also sits in its session's message tree
// (types.MetaToolUseID, types.MetaParentFactID): following parent_fact_id
// up to the nearest user fact gives the prompt the read served. With
// read_query and read_returned below, that links the prompt,
// the query shmem was given, and what it returned, with no key of the
// read's own.
//
// The label's value and the keys beside it are reserved in the metadata
// key registry (types/metakeys.go), so a user or agent may not write
// them. kind itself is the caller's for every other value, and a fact
// whose kind holds one keeps it: shmem does not put the label on it (see
// Label).
//
// Read facts sync to their owner's own account but are never shared to a
// team: a read's result can quote facts that were shared with the reader,
// and sharing rules for reads are not worked out yet.
package readfact

import (
	"encoding/json"
	"regexp"
	"strings"

	"github.com/second-moment-ai/shmem/internal/types"
)

// Key is the metadata key the label lives under; Kind is its value on a
// read fact.
const (
	Key  = types.MetaKind
	Kind = types.KindRead
)

// OldKey is the key the label lived under in development builds before
// it moved to Key: shmem_kind=read. Recall and ask do not read it as the
// label. LabelCapture, which the store applies to every write, moves it
// to Key; the store relabels the facts it holds at open, the first time
// and again on every writable open after, for a fact an older process
// wrote straight to the store meanwhile; and Shareable refuses it until
// then. It goes after one release, with the store's relabel.
const OldKey = types.MetaOldKind

// OldKeys pairs each key a development build wrote beside the label under
// OldKey with the key it moved to. Wherever the label moves off OldKey,
// these move with it, so a read a development build stored carries the
// same keys as one stored today. They move only on a fact labelled under
// OldKey: anywhere else the old names are free keys, a caller's.
var OldKeys = []struct{ Old, New string }{
	{"shmem_read_tool", KeyTool},
	{"shmem_read_query", KeyQuery},
	{"shmem_read_returned", KeyReturned},
}

// Excluded returns the facts a read with metadata filter meta leaves out
// by default: the read facts, unless meta filters on Key itself, in which
// case the caller has said which kinds it wants ({"kind": "read"} for
// reads only, {"kind": "feedback"} for no reads) and the filter decides,
// so nothing more is left out. A filter on any other key keeps the
// default. It is the one place recall and ask decide the default; nil
// means exclude nothing.
func Excluded(meta types.MetaFilter) types.MetaFilter {
	if _, ok := meta[Key]; ok {
		return nil
	}
	return types.MetaFilter{Key: {Kind}}
}

// Metadata a capture path adds to a read fact beside the label, where it
// knows them, so the fact says where it came from. Like session_id they
// are capture bookkeeping: they sync to the owner's own account and stay
// with the author when a fact is shared (the metadata key registry,
// internal/types/metakeys.go, says what travels, and these keys stay
// home).
const (
	// KeyTool names the read: ask_memory, recall_memory, shmem ask or
	// shmem query.
	KeyTool = "read_tool"
	// KeyQuery is the question or query the read was given.
	KeyQuery = "read_query"
	// KeyReturned lists the ids of the facts the read returned, comma
	// separated, at most MaxReturned of them.
	KeyReturned = "read_returned"
)

// MaxReturned caps the ids KeyReturned lists. An ask can consult a few
// hundred facts; the first fifty (cited ones first, where known) say
// what it drew on without a metadata value the size of a fact.
const MaxReturned = 50

// readTools are shmem's MCP tools that return memory.
var readTools = []string{"ask_memory", "recall_memory"}

// ToolName returns the bare read tool an MCP tool name refers to
// (ask_memory or recall_memory; see IsReadTool for the spellings), or ""
// when it is not a read tool.
func ToolName(name string) string {
	for _, t := range readTools {
		if name == t || strings.HasSuffix(name, "__"+t) || strings.HasSuffix(name, "_"+t) {
			return t
		}
	}
	return ""
}

// factIDPattern matches a fact id (a UUID).
var factIDPattern = regexp.MustCompile(`\b[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}\b`)

// IDsIn returns the distinct fact ids that appear in text, in order of
// first appearance, at most MaxReturned: what a read's own output names
// (ask_memory's Sources, `shmem query`'s result lines).
func IDsIn(text string) []string {
	var out []string
	seen := map[string]bool{}
	for _, id := range factIDPattern.FindAllString(text, -1) {
		id = strings.ToLower(id)
		if seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
		if len(out) == MaxReturned {
			break
		}
	}
	return out
}

// JoinIDs renders ids as KeyReturned's value: comma separated, at most
// MaxReturned, "" for none.
func JoinIDs(ids []string) string {
	if len(ids) > MaxReturned {
		ids = ids[:MaxReturned]
	}
	return strings.Join(ids, ",")
}

// IsRead reports whether a fact's metadata carries the read label.
func IsRead(meta map[string]string) bool { return meta[Key] == Kind }

// Label puts the read label on meta, allocating it if nil, and returns it.
// A kind meta already holds is kept: kind is the caller's key for every
// value but shmem's own (a share event's, a read's), and shmem never
// writes over a caller's value. Captures write no kind of their own, so
// every read they record is labelled; a fact a caller gave another kind
// is what the caller says it is.
func Label(meta map[string]string) map[string]string {
	if meta == nil {
		meta = map[string]string{}
	}
	if meta[Key] == "" {
		meta[Key] = Kind
	}
	return meta
}

// IsReadTool reports whether an MCP tool name is one of shmem's read tools:
// bare (ask_memory), as an agent harness names it (mcp__shmem__ask_memory,
// mcp__<connector-id>__ask_memory), or as a multiplexing gateway prefixes it
// with a target name (shmem_ask_memory).
func IsReadTool(name string) bool { return ToolName(name) != "" }

// IsReadCapture reports whether captured content records a read: an MCP
// capture of a read tool ("[mcp__shmem__ask_memory] {…}"), or a shell
// tool capture ("[Bash] …"; see shellTools) whose command line runs
// `shmem ask` or `shmem query`. For shell captures it is the parser test
// of the package comment; the capture hook also labels a call it claimed
// a read for. Only these tool-capture shapes count:
// prose that starts with `shmem ask` is a note about shmem, which may be
// shared like any other (the capture hook still counts a typed command:
// IsTypedRead).
func IsReadCapture(content string) bool {
	s := strings.TrimSpace(content)
	if rest, ok := strings.CutPrefix(s, "["); ok {
		if end := strings.IndexByte(rest, ']'); end > 0 {
			if tool := rest[:end]; tool != "Bash" && IsReadTool(tool) {
				return true
			} else if tool == "use_mcp_tool" {
				// Cline records an MCP call as "[use_mcp_tool] server/tool".
				call, _, _ := strings.Cut(strings.TrimSpace(rest[end+1:]), " ")
				if i := strings.LastIndexByte(call, '/'); i >= 0 && IsReadTool(call[i+1:]) {
					return true
				}
			}
		}
	}
	if _, ok := cutShellTool(s); ok {
		return isShmemQueryInvocation(s)
	}
	return false
}

// IsShmemToolCapture reports whether captured content records a call of
// any shmem memory tool, not only a read: a read (IsReadCapture), an MCP
// capture of a shmem server tool ("[mcp__shmem__get_facts] {…}"), or a
// shell capture whose first command runs the shmem program, with any
// subcommand (`shmem stats`, `shmem recall x`). Their output repeats
// stored facts, so whoever weighs what an agent did on its own (uptake)
// leaves them out; it is not a read label, which stays narrower.
func IsShmemToolCapture(content string) bool {
	if IsReadCapture(content) {
		return true
	}
	s := strings.TrimSpace(content)
	if rest, ok := strings.CutPrefix(s, "["); ok {
		if end := strings.IndexByte(rest, ']'); end > 0 && isShmemMCPTool(rest[:end], rest[end+1:]) {
			return true
		}
	}
	cmd, ok := cutShellTool(s)
	if !ok {
		return false
	}
	if i := strings.IndexByte(cmd, '\n'); i >= 0 {
		cmd = cmd[:i]
	}
	return firstIsShmem(cmd, 2)
}

// isShmemMCPTool reports whether a capture's bracketed tool name (and,
// for Cline, the text after it) names a tool of a shmem MCP server,
// however the harness spells the server: mcp__<server>__<tool> with
// "shmem" in the server name (mcp__shmem__, a plugin's
// mcp__plugin_shmem_shmem__, a claude.ai connector's
// mcp__claude_ai_shmem__), a gateway's shmem_<tool>, or Cline's
// "[use_mcp_tool] <server>/<tool>".
func isShmemMCPTool(tool, after string) bool {
	if rest, ok := strings.CutPrefix(tool, "mcp__"); ok {
		server, _, found := strings.Cut(rest, "__")
		return found && strings.Contains(strings.ToLower(server), "shmem")
	}
	if strings.HasPrefix(tool, "shmem_") {
		return true
	}
	if tool == "use_mcp_tool" {
		call, _, _ := strings.Cut(strings.TrimSpace(after), " ")
		server, _, found := strings.Cut(call, "/")
		return found && strings.Contains(strings.ToLower(server), "shmem")
	}
	return false
}

// firstIsShmem reports whether the first command on line, after any cd
// or pushd into a directory, runs the shmem program, looking depth
// levels into a script handed to a shell.
func firstIsShmem(line string, depth int) bool {
	cmds := shellCommands(line)
	c := cmds[0]
	for i := 0; i+1 < len(cmds); i++ {
		prog, _, ok := cutShellWord(c + " ")
		if !ok || (prog != "cd" && prog != "pushd") {
			break
		}
		c = cmds[i+1]
	}
	if prog, _, ok := cutShellWord(skipRunners(c) + " "); ok && isShmemProgram(prog) {
		return true
	}
	if script := unwrapShell(c); depth > 0 && script != c {
		return firstIsShmem(script, depth-1)
	}
	return false
}

// IsTypedRead reports whether a prompt or reply the capture hook is
// storing starts with a `shmem ask` or `shmem query` command, or is a
// shell capture of one. The hook labels these as reads where they are
// typed or run; stored prose that merely starts with the command is a
// note about shmem, which IsReadCapture does not count.
func IsTypedRead(content string) bool { return isShmemQueryInvocation(content) }

// isShmemQueryInvocation reports whether content is a capture of a
// `shmem ask` or `shmem query` command.
//
// In a Bash capture ("[Bash] " prefix) the read may be any command on
// the first line (`cd sub && shmem query x`); other content (a prompt, a
// reply, a bare command) matches only when it starts with the read.
//
// The program may be named by path (`/usr/local/bin/shmem query …`,
// `./bin/shmem ask …`, `C:\tools\shmem.exe ask …`), possibly quoted: its
// basename must be shmem (or shmem.exe), so another program whose path
// merely contains "shmem" (shmem-mcp, ~/shmem/bin/tool) does not match.
func isShmemQueryInvocation(content string) bool {
	s := strings.TrimSpace(content)
	cmd, ok := cutShellTool(s)
	if !ok {
		// Prose (a prompt, a reply) or a bare command: only one that
		// starts with the read, so a turn that merely mentions
		// `shmem ask` after a ( or | is still captured.
		return startsWithShmemRead(s)
	}
	// A Bash capture: the command is the first line (the tool's output
	// follows), and the read may be any command on it.
	if i := strings.IndexByte(cmd, '\n'); i >= 0 {
		cmd = cmd[:i]
	}
	return anyShmemRead(cmd, 2)
}

// anyShmemRead reports whether any command on line is a shmem read,
// looking depth levels into scripts handed to a shell (unwrapShell).
func anyShmemRead(line string, depth int) bool {
	for _, c := range shellCommands(line) {
		if startsWithShmemRead(c) {
			return true
		}
		if script := unwrapShell(c); depth > 0 && script != c && anyShmemRead(script, depth-1) {
			return true
		}
	}
	return false
}

// shellTools are the bracketed tool names under which captures and
// imports record a shell command: Claude Code's Bash, Cursor's
// run_terminal_cmd and terminal, Cline's execute_command and
// run_commands, and Codex's shell.
var shellTools = []string{"Bash", "run_terminal_cmd", "terminal", "execute_command", "run_commands", "shell"}

// cutShellTool returns the command line of a shell capture ("[Bash] cmd"
// and the like; see shellTools) and true, or false for other content.
// Codex's shell function call records its JSON arguments
// (`[shell] {"command":["bash","-lc","shmem ask x"]}`): the command is
// taken from them, its words joined by spaces.
func cutShellTool(s string) (string, bool) {
	for _, t := range shellTools {
		if cmd, ok := strings.CutPrefix(s, "["+t+"] "); ok {
			if strings.HasPrefix(cmd, "{") {
				line, _, _ := strings.Cut(cmd, "\n")
				var args struct {
					Command json.RawMessage `json:"command"`
				}
				if json.Unmarshal([]byte(line), &args) == nil {
					var words []string
					var one string
					if json.Unmarshal(args.Command, &words) == nil {
						return strings.Join(words, " "), true
					} else if json.Unmarshal(args.Command, &one) == nil {
						return one, true
					}
				}
			}
			return cmd, true
		}
	}
	return "", false
}

// unwrapShell returns the script of a command that hands one to a shell
// (`bash -lc shmem ask x`, as Codex records its commands, quoted or not),
// or c unchanged.
func unwrapShell(c string) string {
	prog, rest, ok := cutShellWord(c)
	if !ok {
		return c
	}
	if i := strings.LastIndexAny(prog, "/\\"); i >= 0 {
		prog = prog[i+1:]
	}
	switch prog {
	case "sh", "bash", "zsh":
	default:
		return c
	}
	flag, script, ok := cutShellWord(strings.TrimLeft(rest, " \t"))
	if !ok || !strings.HasPrefix(flag, "-") || !strings.HasSuffix(flag, "c") {
		return c
	}
	script = strings.TrimLeft(script, " \t")
	// A quoted script is the quoted word, whatever follows it
	// (`bash -c 'shmem ask x' 2>&1`); an unquoted one is the rest.
	if q := script; len(q) >= 2 && (q[0] == '"' || q[0] == '\'') {
		if end := strings.IndexByte(q[1:], q[0]); end >= 0 {
			return q[1 : 1+end]
		}
	}
	return script
}

// startsWithShmemRead reports whether s starts with a shmem program word
// (see isShmemProgram) followed by the ask or query subcommand and an
// argument.
//
// Commands that run another (sudo, env, time, nohup, exec, command,
// nice), with their flags and env's assignments, are looked through, and
// so are shmem's own flags before the subcommand (--root /x, --json).
func startsWithShmemRead(s string) bool {
	prog, rest, ok := cutShellWord(skipRunners(s))
	if !ok || !isShmemProgram(prog) {
		return false
	}
	for i := 0; i < 8; i++ {
		rest = strings.TrimLeft(rest, " \t")
		for _, sub := range []string{"ask", "query"} {
			if after, found := strings.CutPrefix(rest, sub); found && after != "" &&
				(after[0] == ' ' || after[0] == '\t' || after[0] == '\n') {
				return true
			}
		}
		flag, r, ok := cutShellWord(rest)
		if !ok || !strings.HasPrefix(flag, "-") {
			return false
		}
		rest = r
		if strings.Contains(flag, "=") {
			continue
		}
		// A flag may take the next word as its value.
		if v, r, ok := cutShellWord(strings.TrimLeft(rest, " \t")); ok &&
			!strings.HasPrefix(v, "-") && v != "ask" && v != "query" {
			rest = r
		}
	}
	return false
}

// runners are commands that run the command after them.
var runners = map[string]bool{"sudo": true, "env": true, "time": true, "nohup": true,
	"exec": true, "command": true, "nice": true, "timeout": true, "stdbuf": true, "doas": true}

// skipRunners drops a leading runner command (see runners) from s, with
// whatever it takes before the command it runs (flags, their values,
// VAR=value words, timeout's duration, other runners): s from the first
// shmem program word within a few words, or s unchanged.
func skipRunners(s string) string {
	w, rest, ok := cutShellWord(s)
	if !ok || !runners[w] {
		return s
	}
	for i := 0; i < 8; i++ {
		rest = strings.TrimLeft(rest, " \t")
		w, r, ok := cutShellWord(rest)
		if !ok {
			return s
		}
		if isShmemProgram(w) {
			return rest
		}
		rest = r
	}
	return s
}

// shellCommands splits a command line into its commands at &&, ||, ;, |
// and (, outside quotes, and drops each command's leading spaces and
// variable assignments (`SHMEM_ROOT=/tmp/x shmem query q`).
func shellCommands(line string) []string {
	var cmds []string
	var quote byte
	start := 0
	for i := 0; i < len(line); i++ {
		c := line[i]
		switch {
		case quote != 0:
			if c == quote {
				quote = 0
			}
		case c == '"' || c == '\'':
			quote = c
		case c == ';' || c == '(' || c == '|' || c == '&':
			cmds = append(cmds, line[start:i])
			if (c == '|' || c == '&') && i+1 < len(line) && line[i+1] == c {
				i++
			}
			start = i + 1
		}
	}
	cmds = append(cmds, line[start:])
	for i, c := range cmds {
		c = strings.TrimLeft(c, " \t")
		for {
			word, rest, ok := cutShellWord(c)
			if !ok || !shellAssignment.MatchString(word) {
				break
			}
			c = strings.TrimLeft(rest, " \t")
		}
		cmds[i] = c
	}
	return cmds
}

// shellAssignment matches a variable assignment word (NAME=value).
var shellAssignment = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*=`)

// cutShellWord splits the first word off s: up to the first space or tab,
// or, when s starts with a quote, up to the matching quote (without the
// quotes). rest must begin with a space or tab; ok is false otherwise.
func cutShellWord(s string) (word, rest string, ok bool) {
	if s == "" {
		return "", "", false
	}
	if q := s[0]; q == '"' || q == '\'' {
		end := strings.IndexByte(s[1:], q)
		if end < 0 {
			return "", "", false
		}
		word, rest = s[1:1+end], s[2+end:]
	} else {
		end := strings.IndexAny(s, " \t")
		if end < 0 {
			return "", "", false
		}
		word, rest = s[:end], s[end:]
	}
	if rest == "" || (rest[0] != ' ' && rest[0] != '\t') {
		return "", "", false
	}
	return word, rest, true
}

// isShmemProgram reports whether prog, a command's program word, names
// the shmem binary: its basename, after either path separator, is shmem
// or shmem.exe.
func isShmemProgram(prog string) bool {
	if i := strings.LastIndexAny(prog, "/\\"); i >= 0 {
		prog = prog[i+1:]
	}
	return prog == "shmem" || strings.EqualFold(prog, "shmem.exe")
}
