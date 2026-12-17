package cli

import (
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"
)

// shellWord is one word of a shell command after quote removal. expanded
// marks a word whose value the shell computes ($VAR, $(...), `...`), so
// its text here is not what the program received.
type shellWord struct {
	text     string
	expanded bool
}

// shellSegments splits a shell command into simple commands (split at
// unquoted ; & && | || newlines and parentheses), each a list of words
// with quotes removed, the way sh would pass them as argv. Redirections
// (2>&1, > file, < file) are dropped. ok is false for a command the
// tokenizer cannot follow (an unclosed quote). It is shlex-like, not a
// shell: no aliases, functions or heredoc bodies.
func shellSegments(cmd string) (segs [][]shellWord, ok bool) {
	var cur []shellWord
	var b strings.Builder
	inWord, expanded, redirTarget := false, false, false
	flush := func() {
		if inWord {
			if !redirTarget {
				cur = append(cur, shellWord{b.String(), expanded})
			}
			redirTarget = false
		}
		b.Reset()
		inWord, expanded = false, false
	}
	endSeg := func() {
		flush()
		if len(cur) > 0 {
			segs = append(segs, cur)
		}
		cur = nil
	}
	rs := []rune(cmd)
	for i := 0; i < len(rs); i++ {
		c := rs[i]
		switch {
		case c == ' ' || c == '\t':
			flush()
		case c == '\n' || c == ';' || c == '|' || c == '(' || c == ')':
			endSeg()
		case c == '&':
			if i+1 < len(rs) && rs[i+1] == '>' { // &> file
				flush()
				i++
				for i+1 < len(rs) && rs[i+1] == '>' {
					i++
				}
				redirTarget = true
				continue
			}
			endSeg()
		case c == '>' || c == '<':
			// A word of digits right before is the fd being redirected.
			if inWord && !expanded && isDigits(b.String()) {
				b.Reset()
				inWord = false
			}
			flush()
			for i+1 < len(rs) && (rs[i+1] == '>' || rs[i+1] == '<') {
				i++
			}
			if i+1 < len(rs) && rs[i+1] == '&' { // >&2, 2>&1, >&-
				i++
				for i+1 < len(rs) && (isDigits(string(rs[i+1])) || rs[i+1] == '-') {
					i++
				}
				continue
			}
			redirTarget = true
		case c == '#' && !inWord:
			for i < len(rs) && rs[i] != '\n' {
				i++
			}
			endSeg()
		case c == '\'':
			inWord = true
			j := i + 1
			for j < len(rs) && rs[j] != '\'' {
				j++
			}
			if j >= len(rs) {
				return nil, false
			}
			b.WriteString(string(rs[i+1 : j]))
			i = j
		case c == '"':
			inWord = true
			j := i + 1
			for ; j < len(rs) && rs[j] != '"'; j++ {
				switch rs[j] {
				case '\\':
					if j+1 < len(rs) && strings.ContainsRune("\"\\$`\n", rs[j+1]) {
						j++
					}
				case '$', '`':
					expanded = true
				}
				b.WriteRune(rs[j])
			}
			if j >= len(rs) {
				return nil, false
			}
			i = j
		case c == '\\':
			inWord = true
			if i+1 < len(rs) {
				i++
				if rs[i] != '\n' {
					b.WriteRune(rs[i])
				}
			}
		case c == '$' || c == '`':
			inWord, expanded = true, true
			b.WriteRune(c)
		default:
			inWord = true
			b.WriteRune(c)
		}
	}
	endSeg()
	return segs, true
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// bashReadQueries finds each `shmem ask` / `shmem query` in a shell
// command and returns, per invocation, the query its read recorded as
// the CLI saw it: the positional arguments after flag parsing, joined by
// spaces (what newCLIRead hashes). An invocation whose arguments the
// shell computes ($(...), $VAR) yields "", as does a command the
// tokenizer cannot follow. One that makes no read yields nothing: its
// flags do not parse, it asks for help, or it has no question (both
// commands need one). A command with no invocation (the words only
// quoted, say) yields none.
func bashReadQueries(command string) []string {
	var out []string
	for _, r := range bashReads(command) {
		out = append(out, r.query)
	}
	return out
}

// bashRead is one `shmem ask` / `shmem query` invocation in a shell
// command: its subcommand ("ask" or "query"; "" when the command could
// not be tokenized) and its query as bashReadQueries gives it.
type bashRead struct {
	sub, query string
}

// bashReads is bashReadQueries with each invocation's subcommand.
func bashReads(command string) []bashRead {
	segs, ok := shellSegments(command)
	if !ok {
		return []bashRead{{}}
	}
	var out []bashRead
	for _, seg := range segs {
		for i := 0; i+1 < len(seg); i++ {
			if filepath.Base(seg[i].text) != "shmem" || seg[i].expanded {
				continue
			}
			sub := seg[i+1].text
			if sub != "ask" && sub != "query" {
				continue
			}
			if q, read := parseReadArgs(sub, seg[i+2:]); read {
				out = append(out, bashRead{sub: sub, query: q})
			}
			break
		}
	}
	return out
}

// placeholderWord stands in for a word the shell computes. "0" parses as
// a question and as the value of any value-taking flag (string, int or
// duration). A flag word whose value alone is computed (`--project=$P`,
// `-p$P`) keeps its flag, with "0" as the value, so it still parses as
// that flag rather than as a question.
func placeholderWord(text string) string {
	if strings.HasPrefix(text, "-") {
		if i := strings.IndexAny(text, "$`"); i >= 2 && text[:i] != "--" {
			return text[:i] + "0"
		}
	}
	return "0"
}

// parseReadArgs parses an ask or query invocation's arguments with the
// command's own flag set, plus the root's persistent flags. read is
// false when the invocation cannot have made a read; q is "" when the
// shell computes any of its arguments. A computed word is parsed as a
// placeholder (see placeholderWord), so `shmem ask "$Q" --help` and
// `shmem ask --project "$P"` (no question) still make no read, and
// `shmem ask -n "$N" q` still makes one. A call with a computed word
// whose arguments then fail to parse counts as a read of unknown question.
func parseReadArgs(sub string, words []shellWord) (q string, read bool) {
	args := make([]string, len(words))
	computed := false
	for i, w := range words {
		args[i] = w.text
		if w.expanded {
			args[i], computed = placeholderWord(w.text), true
		}
	}
	var cmd *cobra.Command
	if sub == "ask" {
		cmd = newAskCmd()
	} else {
		cmd = newQueryCmd()
	}
	fs := cmd.Flags()
	fs.String("model", "", "")
	fs.String("ollama-url", "", "")
	fs.BoolP("verbose", "v", false, "")
	help := fs.BoolP("help", "h", false, "")
	if err := fs.Parse(args); err != nil {
		// A placeholder can itself fail to parse (`-v"$X"` becomes
		// `-v0`), so with a computed word a parse error says nothing:
		// the call may have made a read.
		return "", computed
	}
	if *help || fs.NArg() == 0 {
		return "", false
	}
	if computed {
		return "", true
	}
	return strings.Join(fs.Args(), " "), true
}
