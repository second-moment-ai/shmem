// Package notice carries short operator messages to shmem clients on the
// back of the daily update check: "this release has a bug, upgrade",
// "restart your agent session after upgrading", and the like.
//
// The server lists notices in a JSON file it names in SHMEM_NOTICES_FILE
// and returns them from GET /v1/latest next to the latest version
// (internal/ping). The client caches them with the version
// (internal/update) and shows the ones that apply to its own version on
// the same surfaces as the upgrade notice: stderr, `shmem status`, and
// the MCP tools.
//
// A notice's text reaches agents verbatim, so it is treated as untrusted
// input on both ends: Clean drops anything malformed, caps the text,
// flattens it to one printable line, and keeps a link only when it
// points at the host that served it. Format always prefixes the text
// with "shmem notice:", so a reader can tell where it came from.
package notice

import (
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// Severities. Info is shown once; warning and critical once a day for as
// long as they apply.
const (
	Info     = "info"
	Warning  = "warning"
	Critical = "critical"
)

const (
	// MaxText bounds a notice's text, in runes. A notice is a pointer,
	// not documentation: link to the details.
	MaxText = 280
	// MaxNotices bounds how many notices a response may carry.
	MaxNotices = 5
)

// Notice is one operator message.
type Notice struct {
	// ID names the notice, so a client can tell which ones it has shown.
	// Lowercase letters, digits, '.', '_' and '-'; at most 64.
	ID string `json:"id"`
	// Severity is info, warning or critical; empty means info.
	Severity string `json:"severity,omitempty"`
	// Affects limits the notice to some client versions: space-separated
	// comparisons that must all hold, e.g. "<v0.3.59" or
	// ">=v0.3.50 <v0.3.59". Empty means every version.
	Affects string `json:"affects,omitempty"`
	// Text is the message, one line.
	Text string `json:"text"`
	// URL is an optional link for details. Clients keep it only when it
	// is https on the host that served the notice.
	URL string `json:"url,omitempty"`
	// Expires is when the notice stops applying; zero means never.
	Expires time.Time `json:"expires,omitempty"`
}

var idPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

// constraint is one comparison in Affects.
var constraint = regexp.MustCompile(`^(<=|>=|<|>|=)?(v?[0-9]+\.[0-9]+\.[0-9]+)$`)

// Clean returns the notices in ns that are well formed and unexpired at
// now, normalized for display, at most MaxNotices of them. host is the
// host that served them: a URL anywhere else is dropped, the notice kept.
// The server, which is that host, passes "" to keep any https URL.
func Clean(ns []Notice, host string, now time.Time) []Notice {
	var out []Notice
	seen := map[string]bool{}
	for _, n := range ns {
		if len(out) == MaxNotices {
			break
		}
		if !idPattern.MatchString(n.ID) || seen[n.ID] {
			continue
		}
		switch n.Severity {
		case "":
			n.Severity = Info
		case Info, Warning, Critical:
		default:
			continue
		}
		if !validAffects(n.Affects) {
			continue
		}
		if !n.Expires.IsZero() && !now.Before(n.Expires) {
			continue
		}
		n.Text = flatten(n.Text)
		if n.Text == "" {
			continue
		}
		if n.URL != "" && !sameHostHTTPS(n.URL, host) {
			n.URL = ""
		}
		seen[n.ID] = true
		out = append(out, n)
	}
	return out
}

// Applies reports whether n concerns a client running version at now.
// A dev or unparseable version matches only notices with no Affects.
func (n Notice) Applies(version string, now time.Time) bool {
	if !n.Expires.IsZero() && !now.Before(n.Expires) {
		return false
	}
	for _, c := range strings.Fields(n.Affects) {
		m := constraint.FindStringSubmatch(c)
		if m == nil {
			return false
		}
		v, ok := parse(version)
		if !ok {
			return false
		}
		want, _ := parse(m[2])
		cmp := compare(v, want)
		var hold bool
		switch m[1] {
		case "<":
			hold = cmp < 0
		case "<=":
			hold = cmp <= 0
		case ">":
			hold = cmp > 0
		case ">=":
			hold = cmp >= 0
		default:
			hold = cmp == 0
		}
		if !hold {
			return false
		}
	}
	return true
}

// Format renders n as the single line every surface prints.
func (n Notice) Format() string {
	s := "shmem notice: " + n.Text
	if n.Severity == Critical || n.Severity == Warning {
		s = "shmem notice (" + n.Severity + "): " + n.Text
	}
	if n.URL != "" {
		s += " — " + n.URL
	}
	return s
}

// ParseFile reads a notices file: a JSON array of notices, or an object
// with a "notices" array. It does not Clean them.
func ParseFile(data []byte) ([]Notice, error) {
	var list []Notice
	if err := json.Unmarshal(data, &list); err == nil {
		return list, nil
	}
	var obj struct {
		Notices []Notice `json:"notices"`
	}
	if err := json.Unmarshal(data, &obj); err != nil {
		return nil, fmt.Errorf("notices: want a JSON array of notices: %w", err)
	}
	return obj.Notices, nil
}

func validAffects(s string) bool {
	for _, c := range strings.Fields(s) {
		if !constraint.MatchString(c) {
			return false
		}
	}
	return true
}

// flatten makes s one line of printable text, at most MaxText runes:
// control and format characters (escapes, bidi overrides, zero-width
// marks) become spaces, and runs of space collapse.
func flatten(s string) string {
	var b strings.Builder
	space := false
	n := 0
	for _, r := range s {
		if unprintable(r) {
			space = b.Len() > 0
			continue
		}
		if space {
			b.WriteByte(' ')
			n++
			space = false
		}
		if n == MaxText {
			break
		}
		b.WriteRune(r)
		n++
	}
	out := b.String()
	if n >= MaxText {
		out = strings.TrimRightFunc(out, unicode.IsSpace) + "…"
	}
	return out
}

// unprintable is what flatten turns into spaces: whitespace, control
// and format characters (escapes, bidi overrides, zero-width marks).
func unprintable(r rune) bool {
	return unicode.IsSpace(r) || unicode.IsControl(r) || unicode.Is(unicode.Cf, r)
}

func sameHostHTTPS(raw, host string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Hostname() == "" {
		return false
	}
	if strings.IndexFunc(raw, unprintable) >= 0 {
		return false
	}
	return host == "" || strings.EqualFold(u.Hostname(), host)
}

// parse reads vMAJOR.MINOR.PATCH, ignoring a leading "v", a pre-release
// suffix, and a trailing " (commit)".
func parse(s string) ([3]int, bool) {
	f := strings.Fields(s)
	if len(f) == 0 {
		return [3]int{}, false
	}
	s = strings.TrimPrefix(f[0], "v")
	if i := strings.IndexAny(s, "-+"); i >= 0 {
		s = s[:i]
	}
	parts := strings.Split(s, ".")
	var v [3]int
	if len(parts) != 3 {
		return v, false
	}
	for i, p := range parts {
		x, err := strconv.Atoi(p)
		if err != nil || x < 0 {
			return v, false
		}
		v[i] = x
	}
	return v, true
}

func compare(a, b [3]int) int {
	for i := range a {
		if a[i] != b[i] {
			if a[i] < b[i] {
				return -1
			}
			return 1
		}
	}
	return 0
}
