// Package identsplit splits code identifiers into their word parts for
// keyword search, behind the SHMEM_EXP_TOOL_FIELDS experiment.
//
// The FTS5 index's unicode61 tokenizer already splits on every character
// that is not a letter or digit, so snake_case names, paths, flags, URLs and
// dotted or dashed names are searchable by their parts. What it keeps whole
// is a run of letters and digits that changes case inside it: camelCase and
// PascalCase names (and acronym runs such as "HTTPServer"). A question that
// names such an identifier by its words, or names it in a different form
// than the stored fact, then shares no keyword with the fact.
//
// Under the experiment, every fact gets a second FTS5 column holding the
// parts of each such identifier (Subtokens), and each query word that is
// such an identifier also matches its parts as a phrase (Parts).
package identsplit

import (
	"os"
	"strconv"
	"strings"
	"sync"
	"unicode"
)

// EnvVar names the experiment setting. Unset or empty: production behaviour.
//
// Values: "1" (index the parts column, weight 1, and expand query words), or
// a comma list of key=value with keys sub (the parts column's BM25 weight,
// > 0), query (1 or 0: expand query words into a parts phrase) and head (1:
// take parts from the first line only). A store's parts index must be built
// and written under one head value.
const EnvVar = "SHMEM_EXP_TOOL_FIELDS"

// FuncName is the SQL function, registered on every connection while the
// experiment is on, that returns IndexParts of its argument.
const FuncName = "shmem_subtokens"

// Setting is the parsed experiment setting.
type Setting struct {
	On        bool
	SubWeight float64
	Query     bool
	// HeadOnly takes the parts from the fact's first line only (for a tool
	// fact, the tool name and its input), not from its output.
	HeadOnly bool
}

var (
	once    sync.Once
	setting Setting
)

// Exp returns the experiment setting from the environment (read once).
func Exp() Setting {
	once.Do(func() { setting = Parse(os.Getenv(EnvVar)) })
	return setting
}

// Parse parses an EnvVar value. An unparseable value leaves the experiment
// off rather than half on.
func Parse(v string) Setting {
	v = strings.TrimSpace(v)
	if v == "" || v == "0" {
		return Setting{}
	}
	s := Setting{On: true, SubWeight: 1, Query: true}
	if v == "1" {
		return s
	}
	for _, kv := range strings.Split(v, ",") {
		k, val, ok := strings.Cut(strings.TrimSpace(kv), "=")
		if !ok {
			return Setting{}
		}
		switch k {
		case "sub":
			w, err := strconv.ParseFloat(val, 64)
			if err != nil || w <= 0 {
				return Setting{}
			}
			s.SubWeight = w
		case "query":
			s.Query = val == "1"
		case "head":
			s.HeadOnly = val == "1"
		default:
			return Setting{}
		}
	}
	return s
}

// Parts returns the lowercased word parts of one alphanumeric run when it
// changes case inside it ("fooBar" -> foo, bar; "HTTPServer" -> http,
// server), and nil when the tokenizer would already index those parts (a run
// with no internal case change has one part). Digits stay attached to the
// letters before them, so hashes, versions and numbered names are not cut.
func Parts(run string) []string {
	rs := []rune(run)
	var parts []string
	start := 0
	for i := 1; i < len(rs); i++ {
		prev, cur := rs[i-1], rs[i]
		boundary := false
		switch {
		case unicode.IsUpper(cur) && (unicode.IsLower(prev) || unicode.IsDigit(prev)):
			// fooBar, v2Beta
			boundary = true
		case unicode.IsUpper(prev) && unicode.IsUpper(cur) && i+1 < len(rs) && unicode.IsLower(rs[i+1]):
			// HTTPServer: the last capital of an acronym starts the next word
			boundary = true
		}
		if boundary {
			parts = append(parts, strings.ToLower(string(rs[start:i])))
			start = i
		}
	}
	if len(parts) == 0 {
		return nil
	}
	return append(parts, strings.ToLower(string(rs[start:])))
}

// IndexParts is the parts column's text for a fact's content under the
// current setting: Subtokens of the content, or of its first line when
// HeadOnly is set. It is what FuncName computes.
func IndexParts(content string) string {
	if Exp().HeadOnly {
		if i := strings.IndexByte(content, '\n'); i >= 0 {
			content = content[:i]
		}
	}
	return Subtokens(content)
}

// Subtokens returns the parts of every case-changing identifier in text,
// space-separated, each identifier's parts in order and identifiers in order
// of first appearance (each once). It is the text of the parts column.
func Subtokens(text string) string {
	var b strings.Builder
	seen := map[string]bool{}
	forRuns(text, func(run string) {
		if seen[run] {
			return
		}
		seen[run] = true
		ps := Parts(run)
		if ps == nil {
			return
		}
		if b.Len() > 0 {
			b.WriteByte(' ')
		}
		b.WriteString(strings.Join(ps, " "))
	})
	return b.String()
}

// forRuns calls fn on each maximal run of letters and digits in text.
func forRuns(text string, fn func(string)) {
	start := -1
	for i, r := range text {
		alnum := unicode.IsLetter(r) || unicode.IsDigit(r)
		if alnum && start < 0 {
			start = i
		} else if !alnum && start >= 0 {
			fn(text[start:i])
			start = -1
		}
	}
	if start >= 0 {
		fn(text[start:])
	}
}

// QueryPhrases maps each lowercased query word (as the keyword tokenizer
// produces it: letters, digits and underscores) whose original form splits
// into more than one part to the parts phrase of that form, across its
// underscore-separated pieces ("getUser_id" -> "get user id").
func QueryPhrases(query string) map[string]string {
	out := map[string]string{}
	word := func(w string) {
		if w == "" {
			return
		}
		var all []string
		split := false
		for _, piece := range strings.Split(w, "_") {
			if piece == "" {
				continue
			}
			if ps := Parts(piece); ps != nil {
				all = append(all, ps...)
				split = true
			} else {
				all = append(all, strings.ToLower(piece))
			}
		}
		if split && len(all) > 1 {
			out[strings.ToLower(w)] = strings.Join(all, " ")
		}
	}
	start := -1
	for i, r := range query {
		in := r < 128 && (unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_')
		if in && start < 0 {
			start = i
		} else if !in && start >= 0 {
			word(query[start:i])
			start = -1
		}
	}
	if start >= 0 {
		word(query[start:])
	}
	return out
}
