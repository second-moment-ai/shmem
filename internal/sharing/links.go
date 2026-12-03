package sharing

import (
	"regexp"
	"strings"
)

// A coding agent signs what it writes with a link back to its session:
// a "Claude-Session:" trailer on a commit message, the session's URL on
// the last line of a PR body, or a link to an artifact it published.
// Those pages are private to the author's account, so the link is no
// use to a reader and says where the author's sessions live.
// ScrubLinks takes them out by their shape, as ScrubPaths does paths.

// privateLinkRe matches a link to an agent session or an artifact, with
// or without its scheme. Trailing sentence punctuation is not part of
// it.
var privateLinkRe = regexp.MustCompile(`(?i)(?:https?://)?(?:www\.)?claude\.ai/(?:code/session_|artifacts?/)[A-Za-z0-9_\-/]*(?:[?#][A-Za-z0-9_\-=&%./]*[A-Za-z0-9_\-=&%/])?`)

// privateMarkdownLinkRe matches a markdown link whose destination is a
// private link: label and all.
var privateMarkdownLinkRe = regexp.MustCompile(`\[[^\]\n]*\]\(\s*<?` + privateLinkRe.String() + `>?\s*\)`)

// sessionTrailerRe matches a session trailer line, whatever follows the
// key.
var sessionTrailerRe = regexp.MustCompile(`(?i)^\s*Claude-Session\s*:`)

// LinkPlaceholder stands where a private link was inside a sentence:
// the placeholder a redaction uses for a URL.
const LinkPlaceholder = "[url]"

// ScrubLinks returns s without its links to agent sessions and
// artifacts. A line that is only a session trailer or only such a link
// (bare, in a markdown link, behind a bullet or an emoji) is dropped;
// a link inside a sentence becomes LinkPlaceholder, a markdown link
// keeping its label.
func ScrubLinks(s string) string {
	low := strings.ToLower(s)
	if !strings.Contains(low, "claude.ai/") && !strings.Contains(low, "claude-session") {
		return s
	}
	lines := strings.Split(s, "\n")
	out := make([]string, 0, len(lines))
	changed := false
	for i, line := range lines {
		drop := sessionTrailerRe.MatchString(line)
		if !drop && privateLinkRe.MatchString(line) {
			rest := privateLinkRe.ReplaceAllString(privateMarkdownLinkRe.ReplaceAllString(line, ""), "")
			drop = !strings.ContainsFunc(rest, isWordRune)
			if !drop {
				line = privateLinkRe.ReplaceAllString(line, LinkPlaceholder)
				changed = true
			}
		}
		if !drop {
			out = append(out, line)
			continue
		}
		changed = true
		// The blank line that set the dropped one apart goes with it,
		// unless text follows that it still sets apart.
		last := i == len(lines)-1 || strings.TrimSpace(lines[i+1]) == ""
		if last && len(out) > 0 && strings.TrimSpace(out[len(out)-1]) == "" {
			out = out[:len(out)-1]
		}
	}
	if !changed {
		return s
	}
	res := strings.Join(out, "\n")
	if strings.TrimSpace(res) == "" {
		// Nothing but the link: say one was here, so the fact isn't empty.
		return LinkPlaceholder
	}
	return res
}

func isWordRune(r rune) bool {
	return r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r > 0x7f && !isSymbol(r)
}

// isSymbol reports whether a non-ASCII rune is decoration rather than
// text: emoji, dingbats, arrows, bullets and their joiners.
func isSymbol(r rune) bool {
	switch {
	case r >= 0x2000 && r <= 0x2bff, // punctuation, arrows, symbols, dingbats
		r >= 0xfe00 && r <= 0xfe0f,   // variation selectors
		r >= 0x1f000 && r <= 0x1faff, // emoji
		r == 0xa0, r == 0xb7:
		return true
	}
	return false
}
