package benchmarks

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// questionFilter is an explicit list of question ids a run is restricted to,
// from LONGMEMEVAL_ID_FILE.
//
// It carries a digest because a filtered arm and a full arm are otherwise
// indistinguishable once written: both are "<model>.json" holding an accuracy.
// Ranking 30 questions against 500 is the same class of error as ranking two
// corpora against each other, and is handled the same way.
type questionFilter struct {
	// Source is the file's base name only. The path would carry the
	// operator's home directory into a committed result file, which is the
	// leak corpusInfo.Name already exists to avoid.
	Source string
	IDs    []string // de-duplicated, sorted
	Digest string   // sha256 over the sorted ids, first 12 hex
}

// filterInfo is the result-file shape of a questionFilter.
type filterInfo struct {
	Source      string   `json:"source"`
	Count       int      `json:"count"`
	Digest      string   `json:"sha256"`
	QuestionIDs []string `json:"question_ids"`
}

// info is nil-safe so callers need not branch: an unfiltered run records no
// filter object at all rather than an empty one.
func (f *questionFilter) info() *filterInfo {
	if f == nil {
		return nil
	}
	return &filterInfo{
		Source:      f.Source,
		Count:       len(f.IDs),
		Digest:      f.Digest,
		QuestionIDs: f.IDs,
	}
}

// digestOf is separated so the test for it does not need a file on disk.
func digestOf(ids []string) string {
	sum := sha256.Sum256([]byte(strings.Join(ids, "\n")))
	return hex.EncodeToString(sum[:])[:12]
}

// loadQuestionFilter reads LONGMEMEVAL_ID_FILE, or returns nil when unset.
func loadQuestionFilter(t *testing.T) *questionFilter {
	t.Helper()

	path := os.Getenv("LONGMEMEVAL_ID_FILE")
	if path == "" {
		return nil
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("LONGMEMEVAL_ID_FILE %s: %v", path, err)
	}

	seen := make(map[string]bool)
	var ids []string
	for _, line := range strings.Split(string(raw), "\n") {
		id := strings.TrimSpace(line)
		if id == "" || strings.HasPrefix(id, "#") {
			continue
		}
		if !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		t.Fatalf("LONGMEMEVAL_ID_FILE %s: no question ids found", path)
	}
	sort.Strings(ids)

	return &questionFilter{
		Source: filepath.Base(path),
		IDs:    ids,
		Digest: digestOf(ids),
	}
}

// apply narrows items to the filter, failing if any listed id is absent --
// a typo'd id that silently measured nothing would be worse than no filter.
func (f *questionFilter) apply(t *testing.T, items []longMemEvalItem) []longMemEvalItem {
	t.Helper()
	if f == nil {
		return items
	}

	want := make(map[string]bool, len(f.IDs))
	for _, id := range f.IDs {
		want[id] = true
	}

	filtered := make([]longMemEvalItem, 0, len(want))
	for _, item := range items {
		if want[item.QuestionID] {
			filtered = append(filtered, item)
		}
	}
	if len(filtered) != len(want) {
		found := make(map[string]bool, len(filtered))
		for _, item := range filtered {
			found[item.QuestionID] = true
		}
		var missing []string
		for _, id := range f.IDs {
			if !found[id] {
				missing = append(missing, id)
			}
		}
		t.Fatalf("LONGMEMEVAL_ID_FILE %s listed %d ids, %d matched the corpus; missing: %s",
			f.Source, len(want), len(filtered), strings.Join(missing, ", "))
	}

	t.Logf("Question filter %s (%s): restricted to %d questions",
		f.Source, f.Digest, len(filtered))
	return filtered
}

// dirsCollide reports why two output dirs are not safely separate, or "" when
// they are. Nesting matters in BOTH directions: results/study/sub and the
// parent of results/study are equally capable of landing a partial arm beside
// a full one. Kept pure so the rule is testable without re-execing the test
// binary to catch a t.Fatalf.
func dirsCollide(configured, out string) string {
	absCfg, errA := filepath.Abs(configured)
	absOut, errB := filepath.Abs(out)
	if errA != nil || errB != nil {
		return "" // cannot resolve; the caller's other checks still apply
	}
	if absCfg == absOut {
		return "is the same as"
	}
	for _, pair := range [][2]string{{absCfg, absOut}, {absOut, absCfg}} {
		if rel, err := filepath.Rel(pair[0], pair[1]); err == nil && rel != "." && !strings.HasPrefix(rel, "..") {
			return "is nested with"
		}
	}
	return ""
}

// requireFilteredOutputDir keeps a filtered run away from a full run's results.
//
// Without this, pointing LONGMEMEVAL_ID_FILE at an existing study config
// overwrites a paid 500-question file with the listed ids alone. The
// before/after pair is the whole point of a filtered run, so the previous file
// is protected rather than replaced.
func requireFilteredOutputDir(t *testing.T, configured string) string {
	t.Helper()

	dir := os.Getenv("STUDY_OUTPUT_DIR")
	if dir == "" {
		t.Fatalf("LONGMEMEVAL_ID_FILE is set, so STUDY_OUTPUT_DIR must be too.\n"+
			"A filtered run writes a partial arm; sending it to the configured\n"+
			"output dir (%s) would overwrite a full run's results with a subset.\n"+
			"  STUDY_OUTPUT_DIR=%s-scratch go test -run TestLongMemEvalStudy ./benchmarks/",
			configured, strings.TrimSuffix(configured, "/"))
	}

	if why := dirsCollide(configured, dir); why != "" {
		t.Fatalf("STUDY_OUTPUT_DIR (%s) %s the config's output_dir (%s); use a separate directory",
			dir, why, configured)
	}

	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatalf("Create STUDY_OUTPUT_DIR %s: %v", dir, err)
	}
	return dir
}

// protectExistingResult refuses to clobber a previous filtered run, because
// the before/after pair is the entire point of iterating on a prompt.
func protectExistingResult(t *testing.T, resultPath string) {
	t.Helper()

	if _, err := os.Stat(resultPath); err != nil {
		return
	}
	if os.Getenv("STUDY_OUTPUT_OVERWRITE") != "1" {
		t.Fatalf("%s already exists.\n"+
			"Comparing a prompt change needs the previous run kept, so this is\n"+
			"not overwritten by default. Use a new STUDY_OUTPUT_DIR, or set\n"+
			"STUDY_OUTPUT_OVERWRITE=1 to replace it.", resultPath)
	}

	// A stale batch sidecar is the sharpest edge here: phase 2 resumes
	// state.QABatchID, so an overwritten run would collect the PREVIOUS
	// prompt's answers from Anthropic and report them as the new ones.
	batchPath := resultPath + ".batch"
	if err := os.Remove(batchPath); err == nil {
		t.Logf("Removed stale batch state %s (it would have returned the previous prompt's answers)", batchPath)
	}
	if err := os.Remove(resultPath); err != nil {
		t.Fatalf("Remove %s: %v", resultPath, err)
	}
}

// --- tests for the above ---

func TestQuestionFilterDigestIsOrderIndependent(t *testing.T) {
	a := digestOf([]string{"q1", "q2", "q3"})
	b := digestOf([]string{"q1", "q2", "q3"})
	c := digestOf([]string{"q1", "q2"})
	if a != b {
		t.Errorf("same ids must digest the same: %s vs %s", a, b)
	}
	if a == c {
		t.Errorf("different id sets must digest differently")
	}
}

func TestLoadQuestionFilterDeduplicatesAndSorts(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "ids.txt")
	body := "# a comment\nq3\nq1\n\n  q2  \nq1\n"
	if err := os.WriteFile(path, []byte(body), 0644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LONGMEMEVAL_ID_FILE", path)

	f := loadQuestionFilter(t)
	if f == nil {
		t.Fatal("want a filter")
	}
	want := []string{"q1", "q2", "q3"}
	if fmt.Sprint(f.IDs) != fmt.Sprint(want) {
		t.Errorf("IDs = %v, want %v", f.IDs, want)
	}
	if f.Source != "ids.txt" {
		t.Errorf("Source = %q, want the base name only (no path)", f.Source)
	}
	if strings.ContainsAny(f.Source, "/\\") {
		t.Errorf("Source %q leaks a path", f.Source)
	}
}

func TestLoadQuestionFilterNilWhenUnset(t *testing.T) {
	t.Setenv("LONGMEMEVAL_ID_FILE", "")
	if f := loadQuestionFilter(t); f != nil {
		t.Errorf("want nil filter when LONGMEMEVAL_ID_FILE is unset, got %+v", f)
	}
}

func TestFilterInfoIsNilSafe(t *testing.T) {
	var f *questionFilter
	if f.info() != nil {
		t.Error("an unfiltered run must record no filter object")
	}
}

func TestDirsCollide(t *testing.T) {
	cases := []struct {
		name            string
		configured, out string
		wantCollision   bool
	}{
		{"identical", "results/study", "results/study", true},
		{"identical via dot", "results/study", "results/./study", true},
		{"out inside configured", "results/study", "results/study/scratch", true},
		{"configured inside out", "results/study/sub", "results/study", true},
		{"siblings", "results/study", "results/scratch", false},
		{"unrelated", "results/study", "/tmp/elsewhere", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := dirsCollide(tc.configured, tc.out)
			if (got != "") != tc.wantCollision {
				t.Errorf("dirsCollide(%q, %q) = %q, want collision=%v",
					tc.configured, tc.out, got, tc.wantCollision)
			}
		})
	}
}

func TestProtectExistingResultRemovesStaleBatchState(t *testing.T) {
	dir := t.TempDir()
	result := filepath.Join(dir, "claude-opus-5.json")
	batch := result + ".batch"
	for _, f := range []string{result, batch} {
		if err := os.WriteFile(f, []byte("{}"), 0644); err != nil {
			t.Fatal(err)
		}
	}

	t.Setenv("STUDY_OUTPUT_OVERWRITE", "1")
	protectExistingResult(t, result)

	// The sidecar is the point: phase 2 resumes state.QABatchID, so leaving it
	// behind would make the next run collect the PREVIOUS prompt's answers.
	if _, err := os.Stat(batch); err == nil {
		t.Error("stale .batch sidecar survived; the next run would return the previous prompt's answers")
	}
	if _, err := os.Stat(result); err == nil {
		t.Error("result file survived an explicit overwrite")
	}
}

func TestProtectExistingResultIsNoopWhenAbsent(t *testing.T) {
	// No file, no overwrite flag: must not fail. A fresh scratch dir is the
	// normal case for a filtered run.
	protectExistingResult(t, filepath.Join(t.TempDir(), "nothing.json"))
}
