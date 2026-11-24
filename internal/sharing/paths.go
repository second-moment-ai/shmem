package sharing

import (
	"regexp"
	"strings"
)

// A nominated span is written on someone's machine, and what an agent
// ran or read there names it: home directories carry a user name, and a
// coding agent's scratch and temp directories carry session ids and the
// project's full path, encoded with dashes. None of that helps a reader,
// and some of it says more than the author meant to (a private repo's
// name inside a scratch path). ScrubPaths rewrites these by their shape,
// on any machine, since the server that scans a span can't know the
// home directory of the client that captured it.

var pathRewrites = []struct {
	re   *regexp.Regexp
	with string
}{
	// Session scratch and temp directories, with whatever they're under.
	{regexp.MustCompile(`(?:/private)?/tmp/claude-\d+/[^/\s"'` + "`" + `]+/[0-9a-fA-F-]{36}/`), "<tmp>/"},
	{regexp.MustCompile(`(?:/private)?/var/folders/[^/\s]+/[^/\s]+/T/`), "<tmp>/"},
	// Home directories: macOS, Linux, Windows. /Users/Shared isn't one.
	{regexp.MustCompile(`/Users/(?:[A-Za-z0-9._-]+)(/|\b)`), "~$1"},
	{regexp.MustCompile(`/home/(?:[A-Za-z0-9._-]+)(/|\b)`), "~$1"},
	{regexp.MustCompile(`(?i)\b[A-Z]:\\Users\\[^\\\s"']+`), "~"},
	// An agent's project directory named after its path, as Claude Code
	// names ~/.claude/projects/-Users-alice-src-app: the home part goes.
	{regexp.MustCompile(`-(?:Users|home)-[A-Za-z0-9._]+-`), "-~-"},
}

// ScrubPaths returns s with home directories written as ~ and agent
// session scratch and temp directories as <tmp>; see pathRewrites.
func ScrubPaths(s string) string {
	if !strings.ContainsAny(s, `/\-`) {
		return s
	}
	shared := strings.Contains(s, "/Users/Shared")
	if shared {
		s = strings.ReplaceAll(s, "/Users/Shared", "\x00SHARED\x00")
	}
	for _, r := range pathRewrites {
		s = r.re.ReplaceAllString(s, r.with)
	}
	if shared {
		s = strings.ReplaceAll(s, "\x00SHARED\x00", "/Users/Shared")
	}
	return s
}
