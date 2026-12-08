package rankterms

import (
	"fmt"
	"math/rand/v2"
	"regexp"
	"slices"
	"strings"
	"testing"
)

func TestIdentifiers(t *testing.T) {
	content := "Fixed internal/qa/qa.go in #392 (commit 3026d9f): fact_idents and recallResult now use RecallOptions; see abcdef and #7."
	got := Identifiers(content)
	want := []string{"internal qa qa go", "recallresult", "recalloptions", "fact idents", "3026d9f", "#392"}
	for _, w := range want {
		if !slices.Contains(got, w) {
			t.Errorf("Identifiers missing %q; got %q", w, got)
		}
	}
	for _, bad := range []string{"abcdef", "#7", "fixed", "commit"} {
		if slices.Contains(got, bad) {
			t.Errorf("Identifiers kept %q; got %q", bad, got)
		}
	}
	for i := 1; i < len(got); i++ {
		if len(got[i]) > len(got[i-1]) {
			t.Errorf("Identifiers not longest first: %q", got)
		}
	}
}

func TestIdentifiersCapped(t *testing.T) {
	var b strings.Builder
	for i := range 100 {
		fmt.Fprintf(&b, "name_%d ", i)
	}
	if n := len(Identifiers(b.String())); n != MaxSeedIdentifiers {
		t.Errorf("Identifiers = %d keys, want %d", n, MaxSeedIdentifiers)
	}
	if n := len(IndexKeys(b.String() + b.String())); n != 100 {
		t.Errorf("IndexKeys = %d keys, want the 100 distinct", n)
	}
	b.Reset()
	for i := range 1000 {
		fmt.Fprintf(&b, "name_%d ", i)
	}
	if n := len(IndexKeys(b.String())); n != MaxKeysPerFact {
		t.Errorf("IndexKeys = %d keys, want %d", n, MaxKeysPerFact)
	}
}

// A path is indexed under each tail of its segments, so the absolute and
// the repository-relative spelling of one file share a key.
func TestIndexKeysPathTails(t *testing.T) {
	abs := IndexKeys("opened /home/user/repo/internal/qa/qa.go")
	rel := Identifiers("edit internal/qa/qa.go")
	if len(rel) != 1 || !slices.Contains(abs, rel[0]) {
		t.Errorf("relative %q not among the absolute path's keys %q", rel, abs)
	}
	for _, k := range abs {
		if len(k) < minKeyLen {
			t.Errorf("key %q shorter than %d", k, minKeyLen)
		}
	}
}

func TestWords(t *testing.T) {
	if got := Words("Hello, wörld! x_y 42", 100); !slices.Equal(got, []string{"hello", "wörld", "x", "y", "42"}) {
		t.Errorf("Words = %q", got)
	}
	if got := DistinctWords("a b a c b", 100); !slices.Equal(got, []string{"a", "b", "c"}) {
		t.Errorf("DistinctWords = %q", got)
	}
	// The cut ends on a whole character.
	if got := Truncate("aé", 2); got != "a" {
		t.Errorf("Truncate = %q, want %q", got, "a")
	}
	if WordHash("a") == WordHash("b") {
		t.Error("WordHash collides on a and b")
	}
}

func BenchmarkIndexKeys(b *testing.B) {
	text := strings.Repeat("ran go test ./internal/qa/... at 3026d9f for #392; fact_idents RecallOptions ok 0.42s plain words here and there\n", 20)
	b.SetBytes(int64(len(text)))
	for b.Loop() {
		IndexKeys(text)
	}
}

func BenchmarkWords(b *testing.B) {
	text := strings.Repeat("ran go test ./internal/qa/... at 3026d9f for #392; fact_idents RecallOptions ok 0.42s plain words here and there\n", 20)
	b.SetBytes(int64(len(text)))
	for b.Loop() {
		DistinctWords(text, ScanChars)
	}
}

// matches agrees with the regular expression it replaces, on text built
// from the characters that decide a match.
func TestMatchesAgreesWithRegexp(t *testing.T) {
	re := regexp.MustCompile(`(?:[\w.-]+/)+[\w.-]+|\b[0-9a-f]{7,40}\b|#\d{2,6}\b|\b[A-Za-z][A-Za-z0-9]*(?:_[A-Za-z0-9]+)+\b|\b[a-z]+[A-Z][A-Za-z0-9]*\b|\b[A-Z][a-z0-9]+[A-Z][A-Za-z0-9]*\b`)
	pieces := []string{"a", "b", "f", "Q", "Z", "x", "0", "7", "_", "/", ".", "-", "#", " ", ":", "é", "deadbeef", "3026d9f", "abc1234", "#392", "#1234567", "fact_idents", "recallResult", "RecallResult", "HTTPServer", "a__b", "_x", "x_", "//", "./", "12", "123456"}
	rng := rand.New(rand.NewPCG(1, 2))
	for range 20000 {
		var b strings.Builder
		for range 1 + rng.IntN(12) {
			b.WriteString(pieces[rng.IntN(len(pieces))])
		}
		s := b.String()
		var want []string
		for _, m := range re.FindAllString(s, -1) {
			if isHex(m) && !strings.ContainsAny(m, "0123456789") {
				continue
			}
			want = append(want, m)
		}
		var got []string
		for _, m := range matches(s) {
			got = append(got, m.text)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("matches(%q) = %q, regexp finds %q", s, got, want)
		}
	}
}
