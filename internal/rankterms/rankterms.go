// Package rankterms reads the two kinds of term the model-free ranking
// stages use from a fact's text: words, for the document frequencies the
// light reranker scores with, and identifiers (paths, hashes, issue and
// pull request numbers, snake_case and camelCase names), for the links
// between facts that share a rare one. No model is involved; both are
// pattern matches, so the store can index them at write time.
package rankterms

import (
	"sort"
	"strings"
	"unicode"
)

// ScanChars is how much of a fact the stored word statistics read, so
// indexing a fact costs at most a bounded amount however long it is.
const ScanChars = 8000

// Words splits the first limit bytes of s into lowercased runs of letters
// and digits. The cut never splits a character.
func Words(s string, limit int) []string {
	return strings.FieldsFunc(strings.ToLower(Truncate(s, limit)), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
}

// DistinctWords is Words without repeats, in first-seen order.
func DistinctWords(s string, limit int) []string {
	ws := Words(s, limit)
	seen := make(map[string]bool, len(ws))
	out := ws[:0]
	for _, w := range ws {
		if !seen[w] {
			seen[w] = true
			out = append(out, w)
		}
	}
	return out
}

// WordHash is the key a word's document frequency is stored under: the
// 64-bit FNV-1a hash of the word, as a signed integer for SQLite.
func WordHash(w string) int64 {
	h := uint64(14695981039346656037)
	for i := 0; i < len(w); i++ {
		h ^= uint64(w[i])
		h *= 1099511628211
	}
	return int64(h)
}

// Truncate returns the first n bytes of s, shortened to end on a whole
// character.
func Truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && n < len(s) && s[n]&0xC0 == 0x80 {
		n--
	}
	return s[:n]
}

// MaxSeedIdentifiers bounds how many identifiers one fact passes links
// through, longest first, so a fact full of names costs a bounded number
// of lookups.
const MaxSeedIdentifiers = 24

// MaxKeysPerFact bounds how many identifier keys the store indexes for
// one fact. A file listing or a dump can hold thousands of paths; the
// rare, specific ones that links use are seldom among a dump's tail.
const MaxKeysPerFact = 256

// minKeyLen is the shortest key kept: shorter ones ("a b", "go") are too
// general to link anything specific.
const minKeyLen = 4

// match is one identifier found in a text.
type match struct {
	text string
	path bool
}

// matches returns the identifier-like tokens in content, in order: paths
// (two or more non-empty segments of letters, digits, "_", "." and "-"
// joined by "/"), hex hashes (7 to 40 lowercase hex digits, at least one a
// digit), issue and pull request numbers ("#" and 2 to 6 digits),
// snake_case names, and camelCase or PascalCase names. A path is read
// whole before its parts could match as names.
//
// It finds what this regular expression finds with FindAllString (less
// hashes with no decimal digit), which a test checks, many times faster:
//
//	(?:[\w.-]+/)+[\w.-]+|\b[0-9a-f]{7,40}\b|#\d{2,6}\b|
//	\b[A-Za-z][A-Za-z0-9]*(?:_[A-Za-z0-9]+)+\b|
//	\b[a-z]+[A-Z][A-Za-z0-9]*\b|\b[A-Z][a-z0-9]+[A-Z][A-Za-z0-9]*\b
func matches(content string) []match {
	var out []match
	n := len(content)
	for i := 0; i < n; {
		c := content[i]
		if c == '#' {
			j := i + 1
			for j < n && isWord(content[j]) {
				j++
			}
			if d := j - i - 1; d >= 2 && d <= 6 && allDigits(content[i+1:j]) {
				out = append(out, match{text: content[i:j]})
				i = j
			} else {
				i++
			}
			continue
		}
		if !isPathChar(c) {
			i++
			continue
		}
		j := i
		for j < n && isPathChar(content[j]) {
			j++
		}
		out = runMatches(content[i:j], out)
		i = j
	}
	return out
}

// runMatches appends the matches in run, a maximal stretch of path
// characters: each stretch of two or more non-empty "/"-separated
// segments is a path, and each word of a lone segment may be a hash or
// a name.
func runMatches(run string, out []match) []match {
	segs := strings.Split(run, "/")
	for i := 0; i < len(segs); {
		if segs[i] == "" {
			i++
			continue
		}
		j := i + 1
		for j < len(segs) && segs[j] != "" {
			j++
		}
		if j-i >= 2 {
			out = append(out, match{text: strings.Join(segs[i:j], "/"), path: true})
		} else {
			for _, w := range strings.FieldsFunc(segs[i], func(r rune) bool { return r == '.' || r == '-' }) {
				if isNameOrHash(w) {
					out = append(out, match{text: w})
				}
			}
		}
		i = j
	}
	return out
}

// isNameOrHash reports whether w, a whole run of letters, digits and
// "_", is a hex hash, a snake_case name, or a camelCase or PascalCase
// name.
func isNameOrHash(w string) bool {
	if len(w) >= 7 && len(w) <= 40 && isHex(w) {
		// A plain word of hex letters ("deadbeef") is not a hash.
		return strings.ContainsAny(w, "0123456789")
	}
	if strings.Contains(w, "_") {
		if !isLetter(w[0]) {
			return false
		}
		parts := strings.Split(w, "_")
		for _, p := range parts {
			if p == "" {
				return false
			}
		}
		return true
	}
	// camelCase: lowercase letters, then an uppercase one.
	k := 0
	for k < len(w) && w[k] >= 'a' && w[k] <= 'z' {
		k++
	}
	if k > 0 {
		return k < len(w) && isUpper(w[k])
	}
	// PascalCase: an uppercase letter, lowercase letters or digits, then
	// an uppercase one.
	if !isUpper(w[0]) {
		return false
	}
	k = 1
	for k < len(w) && (w[k] >= 'a' && w[k] <= 'z' || w[k] >= '0' && w[k] <= '9') {
		k++
	}
	return k > 1 && k < len(w) && isUpper(w[k])
}

func isWord(c byte) bool {
	return isLetter(c) || c >= '0' && c <= '9' || c == '_'
}

func isPathChar(c byte) bool { return isWord(c) || c == '.' || c == '-' || c == '/' }

func isLetter(c byte) bool { return c >= 'a' && c <= 'z' || isUpper(c) }

func isUpper(c byte) bool { return c >= 'A' && c <= 'Z' }

func allDigits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// key is the normalized form an identifier is stored and looked up by:
// its lowercased runs of letters and digits joined by single spaces, so
// "internal/qa/qa.go" and "Internal/QA/qa.go" agree. An issue or pull
// request number keeps its "#", so "#392" is not confused with every 392
// in the store. "" when the key is too short to be specific.
func key(m string) string {
	if strings.HasPrefix(m, "#") {
		return m
	}
	k := strings.Join(Words(m, len(m)), " ")
	if len(k) < minKeyLen {
		return ""
	}
	return k
}

// Identifiers returns the distinct identifier keys in content that a fact
// passes links through: each identifier as written, longest first, at
// most MaxSeedIdentifiers.
func Identifiers(content string) []string {
	seen := map[string]bool{}
	var out []string
	for _, m := range matches(content) {
		k := key(m.text)
		if k == "" || seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, k)
	}
	sort.SliceStable(out, func(i, j int) bool { return len(out[i]) > len(out[j]) })
	if len(out) > MaxSeedIdentifiers {
		out = out[:MaxSeedIdentifiers]
	}
	return out
}

// IndexKeys returns the identifier keys the store indexes content under,
// in first-seen order, at most MaxKeysPerFact. Beyond each identifier
// itself, a path is indexed under every tail of its segments
// ("internal/qa/qa.go" also as "qa/qa.go" and "qa.go"), so a fact that
// names a file by its absolute path links to one that names it relative
// to the repository: a lookup for an identifier finds every fact that
// contains it whole.
func IndexKeys(content string) []string {
	seen := map[string]bool{}
	var out []string
	add := func(k string) bool {
		if k == "" || seen[k] {
			return true
		}
		seen[k] = true
		out = append(out, k)
		return len(out) < MaxKeysPerFact
	}
	for _, m := range matches(content) {
		if !add(key(m.text)) {
			return out
		}
		if !m.path {
			continue
		}
		segs := strings.Split(m.text, "/")
		for i := 1; i < len(segs); i++ {
			if !add(key(strings.Join(segs[i:], "/"))) {
				return out
			}
		}
	}
	return out
}

func isHex(s string) bool {
	for _, r := range s {
		if !strings.ContainsRune("0123456789abcdef", r) {
			return false
		}
	}
	return true
}
