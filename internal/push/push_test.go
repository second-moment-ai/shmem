package push

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestQueueRoundTrip(t *testing.T) {
	root := t.TempDir()
	a := Note{ID: "p-1", Kind: KindConstraint, Text: "a", FactID: "f1"}
	b := Note{ID: "p-2", Kind: KindStale, Text: "b", FactID: "f2"}
	if err := Enqueue(root, "s1", []Note{a}); err != nil {
		t.Fatal(err)
	}
	if err := Enqueue(root, "s1", []Note{b}); err != nil {
		t.Fatal(err)
	}
	if got := Take(root, "other"); len(got) != 0 {
		t.Fatalf("other session took %v", got)
	}
	got := Take(root, "s1")
	if len(got) != 2 || got[0].ID != "p-1" || got[1].ID != "p-2" {
		t.Fatalf("Take = %+v", got)
	}
	if again := Take(root, "s1"); len(again) != 0 {
		t.Fatalf("second Take = %+v, want empty", again)
	}
	entries, _ := os.ReadDir(Dir(root))
	for _, e := range entries {
		if strings.Contains(e.Name(), ".taking.") || strings.Contains(e.Name(), ".tmp") {
			t.Errorf("leftover file %s", e.Name())
		}
	}
}

func TestUnsafeSessionRejected(t *testing.T) {
	root := t.TempDir()
	if err := Enqueue(root, "../escape", []Note{{ID: "p"}}); err == nil {
		t.Fatal("Enqueue accepted a path-traversal session id")
	}
	if _, ok := TryLock(root, "a/b"); ok {
		t.Fatal("TryLock accepted a slash in the session id")
	}
}

func TestLogDelivered(t *testing.T) {
	root := t.TempDir()
	n := Note{ID: "p-1", Kind: KindReversal, FactID: "f1"}
	if err := LogDelivered(root, "s1", "PostToolUse", []Note{n}); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(Dir(root), "delivered.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"id":"p-1"`, `"session":"s1"`, `"hook":"PostToolUse"`, `"kind":"reversed_decision"`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("log %s missing %s", b, want)
		}
	}
}

func TestCountToolUse(t *testing.T) {
	root := t.TempDir()
	var fired []int
	for i := 1; i <= 7; i++ {
		if CountToolUse(root, "s1", 3) {
			fired = append(fired, i)
		}
	}
	if len(fired) != 2 || fired[0] != 3 || fired[1] != 6 {
		t.Fatalf("fired at %v, want [3 6]", fired)
	}
}

func TestTryLock(t *testing.T) {
	root := t.TempDir()
	release, ok := TryLock(root, "s1")
	if !ok {
		t.Fatal("first lock failed")
	}
	if _, ok := TryLock(root, "s1"); ok {
		t.Fatal("second lock succeeded while held")
	}
	release()
	if r, ok := TryLock(root, "s1"); !ok {
		t.Fatal("lock not free after release")
	} else {
		r()
	}

	// A lock older than lockTTL belongs to a crashed check.
	p := sessionPath(root, "s2", ".lock")
	os.MkdirAll(filepath.Dir(p), 0o700)
	os.WriteFile(p, nil, 0o600)
	old := time.Now().Add(-lockTTL - time.Minute)
	os.Chtimes(p, old, old)
	if r, ok := TryLock(root, "s2"); !ok {
		t.Fatal("stale lock not reclaimed")
	} else {
		r()
	}
}

func TestParseVerdicts(t *testing.T) {
	cands := []Candidate{{FactID: "f1"}, {FactID: "f2"}, {FactID: "f3"}}
	reply := "Here you go:\n```json\n[" +
		`{"fact":1,"kind":"constraint","note":"do not X"},` +
		`{"fact":2,"kind":"related","note":"fyi"},` + // kind not allowed
		`{"fact":9,"kind":"stale_assumption","note":"out of range"},` +
		`{"fact":3,"kind":"stale_assumption","note":"  "},` + // empty note
		`{"fact":1,"kind":"reversed_decision","note":"dup fact"}` +
		"]\n```"
	got := ParseVerdicts(reply, cands, nil, "prompt")
	if len(got) != 1 || got[0].FactID != "f1" || got[0].Kind != KindConstraint || got[0].Trigger != "prompt" {
		t.Fatalf("got %+v", got)
	}
	if !strings.HasPrefix(got[0].ID, "p-") {
		t.Errorf("id %q", got[0].ID)
	}

	if got := ParseVerdicts(`[{"fact":1,"kind":"constraint","note":"x"}]`, cands, map[string]bool{"f1": true}, ""); len(got) != 0 {
		t.Fatalf("already-pushed fact delivered again: %+v", got)
	}
	for _, r := range []string{"[]", "no interrupt", "", "[not json]"} {
		if got := ParseVerdicts(r, cands, nil, ""); len(got) != 0 {
			t.Errorf("ParseVerdicts(%q) = %+v", r, got)
		}
	}
}

func TestParseVerdictsCapsNotes(t *testing.T) {
	cands := []Candidate{{FactID: "f1"}, {FactID: "f2"}, {FactID: "f3"}}
	reply := `[{"fact":1,"kind":"constraint","note":"a"},{"fact":2,"kind":"constraint","note":"b"},{"fact":3,"kind":"constraint","note":"c"}]`
	if got := ParseVerdicts(reply, cands, nil, ""); len(got) != maxNotes {
		t.Fatalf("got %d notes, want %d", len(got), maxNotes)
	}
}

func TestFormat(t *testing.T) {
	if Format(nil) != "" {
		t.Fatal("empty notes should format to nothing")
	}
	out := Format([]Note{{ID: "p-ab", Kind: KindReversal, FactID: "f9", Text: "We chose B on Dec 3."}})
	for _, want := range []string{"shmem push", "p-ab", "reversed_decision", "f9", "We chose B on Dec 3."} {
		if !strings.Contains(out, want) {
			t.Errorf("Format output %q missing %q", out, want)
		}
	}
}

func TestJudgePromptTruncatesLongFacts(t *testing.T) {
	long := strings.Repeat("x", maxCandidateChars+100)
	p := JudgePrompt("editing auth.go", []Candidate{{FactID: "f1", Content: long + "\nTAIL"}})
	if strings.Contains(p, "TAIL") {
		t.Fatal("long candidate not truncated")
	}
	if !strings.Contains(p, "editing auth.go") || !strings.Contains(p, "[1]") {
		t.Fatal("prompt missing activity or numbered candidate")
	}
}

func TestDigestNote(t *testing.T) {
	since := time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC)
	if DigestNote(nil, 40, since) != nil {
		t.Fatal("digest with nothing new")
	}
	var shares []Share
	for i := 0; i < maxDigestShares+2; i++ {
		shares = append(shares, Share{By: "frankie", Space: "dan/shmem-team", Title: fmt.Sprintf("title %d", i), Facts: 3})
	}
	shares[0].Title = strings.Repeat("x", maxTitleChars+20)
	n := DigestNote(shares, 40, since)
	if n == nil || n.Kind != KindDigest || n.FactID != "" {
		t.Fatalf("note %+v", n)
	}
	for _, want := range []string{"Of 40 share(s) by teammates since 2026-12-16, these may bear on this task", "frankie shared", "in dan/shmem-team", "and 2 more", "shmem ask", "…"} {
		if !strings.Contains(n.Text, want) {
			t.Errorf("digest %q missing %q", n.Text, want)
		}
	}
	if strings.Contains(n.Text, "title 6") {
		t.Error("digest names more than maxDigestShares shares")
	}
	if out := Format([]Note{*n}); strings.Contains(out, ", fact") {
		t.Errorf("digest formatted with an empty fact id: %q", out)
	}
	if KindDigest.Valid() {
		t.Error("the judge must not be able to return a digest")
	}
}

func TestDigestCursor(t *testing.T) {
	root := t.TempDir()
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	if got := DigestSince(root, now, 7*24*time.Hour); !got.Equal(now.Add(-7 * 24 * time.Hour)) {
		t.Fatalf("first digest since %v", got)
	}
	if err := MarkDigested(root, now); err != nil {
		t.Fatal(err)
	}
	if got := DigestSince(root, now.Add(time.Hour), 7*24*time.Hour); !got.Equal(now) {
		t.Fatalf("digest since %v, want %v", got, now)
	}
}

func TestJudgePromptLabelsShares(t *testing.T) {
	p := JudgePrompt("x", []Candidate{{FactID: "f", When: time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC), Content: "c", From: "dan"}})
	if !strings.Contains(p, "2026-12-20, shared by dan") {
		t.Fatalf("share not labelled: %s", p)
	}
}

func TestParsePicks(t *testing.T) {
	shares := []Share{{Title: "a"}, {Title: "b"}, {Title: "c"}, {Title: "d"}}
	got := ParsePicks("```json\n[3, 1, 3, 9, 2, 4]\n```", shares)
	if len(got) != 3 || got[0].Title != "c" || got[1].Title != "a" || got[2].Title != "b" {
		t.Fatalf("picks %+v", got)
	}
	for _, r := range []string{"[]", "none", "", "[x]"} {
		if got := ParsePicks(r, shares); len(got) != 0 {
			t.Errorf("ParsePicks(%q) = %+v", r, got)
		}
	}
}

func TestUsableTitle(t *testing.T) {
	for title, want := range map[string]bool{
		"LoCoMo evidence recall per golden stack": true,
		"<artifact-view-context artifact=\"x\">":  false,
		"  ":                                      false,
	} {
		if UsableTitle(title) != want {
			t.Errorf("UsableTitle(%q) = %v", title, !want)
		}
	}
}

func TestDigestPrompt(t *testing.T) {
	p := DigestPrompt("rerun LoCoMo", []Share{{By: "frankie", Title: "LoCoMo recall\nper stack"}})
	if !strings.Contains(p, "rerun LoCoMo") || !strings.Contains(p, "[1] frankie: LoCoMo recall per stack") {
		t.Fatalf("prompt: %s", p)
	}
}
