package cli

import (
	"bytes"
	"context"
	"database/sql"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/types"
)

func TestDecideIndexBuild(t *testing.T) {
	est := func(d time.Duration) store.UpgradeEstimate {
		return store.UpgradeEstimate{RankFacts: 1_000_000, RankPerFact: d / 1_000_000}
	}
	for _, c := range []struct {
		name        string
		est         store.UpgradeEstimate
		yes, canAsk bool
		want        indexBuildAction
	}{
		{"nothing to build", store.UpgradeEstimate{}, false, true, indexBuildNothing},
		{"nothing to build, --yes", store.UpgradeEstimate{}, true, true, indexBuildNothing},
		{"3 min builds", est(3 * time.Minute), false, true, indexBuildNow},
		{"5 min plus the margin builds", est(5*time.Minute + 20*time.Second), false, true, indexBuildNow},
		{"50 s builds without a terminal", est(50 * time.Second), false, false, indexBuildNow},
		{"1 min without a terminal defers", est(time.Minute), false, false, indexBuildDefer},
		{"3 min without a terminal defers", est(3 * time.Minute), false, false, indexBuildDefer},
		{"10 min asks", est(10 * time.Minute), false, true, indexBuildAsk},
		{"10 min without a terminal defers", est(10 * time.Minute), false, false, indexBuildDefer},
		{"10 min with --yes builds", est(10 * time.Minute), true, false, indexBuildNow},
	} {
		if got := decideIndexBuild(c.est, c.yes, c.canAsk); got != c.want {
			t.Errorf("%s: decideIndexBuild = %d, want %d", c.name, got, c.want)
		}
	}
}

// indexBuildStore makes a store at a temporary SHMEM_DB_PATH with a few
// facts and returns the path.
func indexBuildStore(t *testing.T) string {
	t.Helper()
	dbPath := t.TempDir()
	t.Setenv("SHMEM_DB_PATH", dbPath)
	st, err := store.Open(filepath.Join(dbPath, "facts"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	for _, id := range []string{"a", "b", "c"} {
		if err := st.Add(types.Fact{ID: types.FactID(id), Source: types.SourceLLM, Timestamp: time.Now(), Content: "fact " + id}); err != nil {
			t.Fatal(err)
		}
	}
	return dbPath
}

// fakeIndexBuild makes the build's estimate d long and answers its
// question: canAsk says whether there is a terminal, answer the answer.
// It returns how many times the question was asked.
func fakeIndexBuild(t *testing.T, d time.Duration, canAsk bool, answer indexBuildAnswer) *int {
	t.Helper()
	asked := 0
	pe, pc, pq := indexBuildEstimate, indexBuildCanAsk, indexBuildConfirm
	t.Cleanup(func() { indexBuildEstimate, indexBuildCanAsk, indexBuildConfirm = pe, pc, pq })
	indexBuildEstimate = func(st *store.FactStore, calibrate bool) (store.UpgradeEstimate, error) {
		e, err := st.EstimateUpgrade(false)
		if e.Empty() {
			return e, err
		}
		return store.UpgradeEstimate{RankFacts: 1_000_000, RankPerFact: d / 1_000_000}, err
	}
	indexBuildCanAsk = func() bool { return canAsk }
	indexBuildConfirm = func(context.Context, io.Writer, string) indexBuildAnswer { asked++; return answer }
	return &asked
}

// deferredState reads the store's marker and the build left.
func deferredState(t *testing.T, dbPath string) (bool, store.UpgradeEstimate) {
	t.Helper()
	st, err := store.Open(filepath.Join(dbPath, "facts"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	_, deferred, err := st.RankBuildDeferred()
	if err != nil {
		t.Fatal(err)
	}
	e, err := st.EstimateUpgrade(false)
	if err != nil {
		t.Fatal(err)
	}
	return deferred, e
}

// setDeferred sets the marker, as a "later" would have.
func setDeferred(t *testing.T, dbPath string) {
	t.Helper()
	st, err := store.Open(filepath.Join(dbPath, "facts"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.SetRankBuildDeferred(true); err != nil {
		t.Fatal(err)
	}
}

// rewindRankIndex gives the store a build to do: a fresh store indexes
// its writes, so the old-fact cursor is moved back over them.
func rewindRankIndex(t *testing.T, dbPath string) {
	t.Helper()
	st, err := store.Open(filepath.Join(dbPath, "facts"))
	if err != nil {
		t.Fatal(err)
	}
	st.Close()
	db, err := sql.Open("sqlite", filepath.Join(dbPath, "facts", "shmem.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`UPDATE rank_index SET value = (SELECT MAX(seq) FROM fact_arrivals) WHERE name = 'low'`); err != nil {
		t.Fatal(err)
	}
}

func TestRunIndexBuild_ShortBuildsWithoutAsking(t *testing.T) {
	dbPath := indexBuildStore(t)
	rewindRankIndex(t, dbPath)
	asked := fakeIndexBuild(t, 2*time.Minute, true, answerLater)
	var out bytes.Buffer
	if err := runIndexBuild(&out, dbPath, indexBuildOpts{}); err != nil {
		t.Fatal(err)
	}
	if *asked != 0 {
		t.Error("a build under 5 minutes asked")
	}
	for _, want := range []string{"about 2 minutes", "Building now", "hooks may be slow", "Index build done"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}
	if deferred, e := deferredState(t, dbPath); deferred || !e.Empty() {
		t.Errorf("after the build: deferred %v, left %+v; want built", deferred, e)
	}
}

func TestRunIndexBuild_LongAsks(t *testing.T) {
	for _, now := range []bool{false, true} {
		dbPath := indexBuildStore(t)
		rewindRankIndex(t, dbPath)
		answer := answerLater
		if now {
			answer = answerNow
		}
		asked := fakeIndexBuild(t, 20*time.Minute, true, answer)
		var out bytes.Buffer
		if err := runIndexBuild(&out, dbPath, indexBuildOpts{}); err != nil {
			t.Fatal(err)
		}
		if *asked != 1 {
			t.Errorf("now=%v: asked %d times, want once", now, *asked)
		}
		deferred, e := deferredState(t, dbPath)
		if now && (deferred || !e.Empty()) {
			t.Errorf("answered now: deferred %v, left %+v; want built", deferred, e)
		}
		if !now {
			if !deferred || e.Empty() {
				t.Errorf("answered later: deferred %v, left %+v; want deferred and left", deferred, e)
			}
			for _, want := range []string{"about 20 minutes", indexBuildCmd, "late at night", "remind you"} {
				if !strings.Contains(out.String(), want) {
					t.Errorf("later: output lacks %q:\n%s", want, out.String())
				}
			}
		}
	}
}

// Without a terminal (or with install --yes) a build of a minute or more
// never waits for an answer: the estimate and the command are printed,
// and the build is deferred. --yes builds anyway.
func TestRunIndexBuild_LongNonInteractiveDefers(t *testing.T) {
	for _, o := range []indexBuildOpts{{}, {noPrompt: true}} {
		dbPath := indexBuildStore(t)
		rewindRankIndex(t, dbPath)
		asked := fakeIndexBuild(t, 2*time.Minute, o.noPrompt, answerNow)
		var out bytes.Buffer
		if err := runIndexBuild(&out, dbPath, o); err != nil {
			t.Fatal(err)
		}
		if *asked != 0 {
			t.Errorf("%+v: asked without a terminal", o)
		}
		if deferred, e := deferredState(t, dbPath); !deferred || e.Empty() {
			t.Errorf("%+v: deferred %v, left %+v; want deferred", o, deferred, e)
		}
		for _, want := range []string{"about 2 minutes", "left for later", indexBuildCmd} {
			if !strings.Contains(out.String(), want) {
				t.Errorf("%+v: output lacks %q:\n%s", o, want, out.String())
			}
		}
	}

	dbPath := indexBuildStore(t)
	rewindRankIndex(t, dbPath)
	setDeferred(t, dbPath)
	fakeIndexBuild(t, 20*time.Minute, false, answerLater)
	if err := runIndexBuild(io.Discard, dbPath, indexBuildOpts{yes: true}); err != nil {
		t.Fatal(err)
	}
	if deferred, e := deferredState(t, dbPath); deferred || !e.Empty() {
		t.Errorf("--yes: deferred %v, left %+v; want built and the marker cleared", deferred, e)
	}
}

// With nothing to build, install and upgrade (quiet) print nothing.
func TestRunIndexBuild_NothingQuiet(t *testing.T) {
	dbPath := indexBuildStore(t)
	var out bytes.Buffer
	if err := runIndexBuild(&out, dbPath, indexBuildOpts{auto: true}); err != nil {
		t.Fatal(err)
	}
	if out.Len() != 0 {
		t.Errorf("quiet with nothing to build printed %q", out.String())
	}
	if err := runIndexBuild(&out, filepath.Join(t.TempDir(), "none"), indexBuildOpts{auto: true}); err != nil || out.Len() != 0 {
		t.Errorf("no store: %v, %q; want nothing", err, out.String())
	}
}

func TestIndexBuildNotice(t *testing.T) {
	deferred := store.UpgradeStatus{Deferred: true, Estimate: store.UpgradeEstimate{RankFacts: 1_000_000, RankPerFact: 150 * time.Microsecond}}
	msg := indexBuildNotice(deferred, "")
	for _, want := range []string{"1,000,000 facts", "about 3 minutes", indexBuildCmd, "late at night", "dropped"} {
		if !strings.Contains(msg, want) {
			t.Errorf("notice lacks %q: %s", want, msg)
		}
	}
	if msg := indexBuildNotice(store.UpgradeStatus{}, ""); msg != "" {
		t.Errorf("nothing to build: notice %q", msg)
	}
	small := store.UpgradeStatus{Estimate: store.UpgradeEstimate{RankFacts: 300, RankPerFact: time.Millisecond}}
	if msg := indexBuildNotice(small, ""); msg != "" {
		t.Errorf("a small backlog nobody deferred, which the background finishes: notice %q", msg)
	}
	small.Deferred = true
	if indexBuildNotice(small, "") == "" {
		t.Error("a deferred build gave no notice")
	}
	if !strings.Contains(msg, "--never") {
		t.Errorf("notice doesn't say how to stop it: %s", msg)
	}
	deferred.Never = true
	if msg := indexBuildNotice(deferred, ""); msg != "" {
		t.Errorf("after never: notice %q", msg)
	}
}

// A build estimated under a minute runs without a terminal.
func TestRunIndexBuild_UnattendedShortBuilds(t *testing.T) {
	dbPath := indexBuildStore(t)
	rewindRankIndex(t, dbPath)
	asked := fakeIndexBuild(t, 30*time.Second, false, answerLater)
	if err := runIndexBuild(io.Discard, dbPath, indexBuildOpts{}); err != nil {
		t.Fatal(err)
	}
	if deferred, e := deferredState(t, dbPath); *asked != 0 || deferred || !e.Empty() {
		t.Errorf("30 s without a terminal: asked %d, deferred %v, left %+v; want built", *asked, deferred, e)
	}
}

func TestParseIndexBuildAnswer(t *testing.T) {
	for in, want := range map[string]indexBuildAnswer{
		"y": answerNow, "Yes": answerNow, "": answerLater, "n": answerLater,
		"later": answerLater, "never": answerNever, " NEVER ": answerNever,
	} {
		if got := parseIndexBuildAnswer(in); got != want {
			t.Errorf("parseIndexBuildAnswer(%q) = %d, want %d", in, got, want)
		}
	}
}

// never, from the question or --never, stops the reminders and the offer
// from install and upgrade, which print one line instead; the build stays
// deferred. Running the command still builds, and clears it.
func TestIndexBuild_Never(t *testing.T) {
	dbPath := indexBuildStore(t)
	rewindRankIndex(t, dbPath)
	asked := fakeIndexBuild(t, 20*time.Minute, true, answerNever)
	if err := runIndexBuild(io.Discard, dbPath, indexBuildOpts{}); err != nil {
		t.Fatal(err)
	}
	if *asked != 1 {
		t.Fatalf("asked %d times, want once", *asked)
	}
	assertNever := func(want bool) {
		t.Helper()
		st, err := store.Open(filepath.Join(dbPath, "facts"))
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		never, _ := st.RankBuildNever()
		_, deferred, _ := st.RankBuildDeferred()
		if never != want || (want && !deferred) {
			t.Errorf("never %v, deferred %v; want never %v (and deferred with it)", never, deferred, want)
		}
	}
	assertNever(true)

	var out bytes.Buffer
	if err := runIndexBuild(&out, dbPath, indexBuildOpts{auto: true}); err != nil {
		t.Fatal(err)
	}
	if *asked != 1 || strings.Count(strings.TrimSpace(out.String()), "\n") != 0 || !strings.Contains(out.String(), "you chose never") || !strings.Contains(out.String(), indexBuildCmd) {
		t.Errorf("install/upgrade after never: asked %d, output %q; want one line, no question", *asked, out.String())
	}
	stamp := filepath.Join(dbPath, "facts", indexBuildRemindStamp)
	old := time.Now().Add(-25 * time.Hour)
	_ = os.Chtimes(stamp, old, old)
	if got := indexBuildReminder(); got != "" {
		t.Errorf("reminder after never: %q", got)
	}

	// The explicit command still offers it, and building clears never.
	fakeIndexBuild(t, 20*time.Minute, true, answerNow)
	if err := runIndexBuild(io.Discard, dbPath, indexBuildOpts{}); err != nil {
		t.Fatal(err)
	}
	assertNever(false)

	// --never on its own.
	if err := neverIndexBuild(io.Discard, dbPath); err != nil {
		t.Fatal(err)
	}
	assertNever(true)
}

// With the reranker and identifier links both off nothing reads the
// ranking index: install and upgrade don't offer the build, and there is
// no reminder.
func TestIndexBuild_RankingStagesOff(t *testing.T) {
	dbPath := indexBuildStore(t)
	rewindRankIndex(t, dbPath)
	setDeferred(t, dbPath)
	t.Setenv("SHMEM_QA_RERANK", "off")
	t.Setenv("SHMEM_QA_IDENT_LINKS", "off")
	asked := fakeIndexBuild(t, 20*time.Minute, true, answerNow)
	var out bytes.Buffer
	if err := runIndexBuild(&out, dbPath, indexBuildOpts{auto: true}); err != nil {
		t.Fatal(err)
	}
	if *asked != 0 || !strings.Contains(out.String(), "SHMEM_QA_RERANK and SHMEM_QA_IDENT_LINKS are off") {
		t.Errorf("asked %d, output %q; want no offer and the reason", *asked, out.String())
	}
	if got := indexBuildReminder(); got != "" {
		t.Errorf("reminder with the stages off: %q", got)
	}
	// One stage on is enough to need the index.
	t.Setenv("SHMEM_QA_IDENT_LINKS", "")
	out.Reset()
	if err := runIndexBuild(&out, dbPath, indexBuildOpts{auto: true}); err != nil {
		t.Fatal(err)
	}
	if *asked != 1 {
		t.Errorf("with identifier links on: asked %d, want the offer", *asked)
	}
}

// The hooks remind of a deferred build at most once a day.
func TestIndexBuildReminder_OnceADay(t *testing.T) {
	dbPath := indexBuildStore(t)
	rewindRankIndex(t, dbPath)
	if got := indexBuildReminder(); got != "" {
		t.Errorf("reminder with nothing deferred and a small backlog: %q", got)
	}
	setDeferred(t, dbPath)
	stamp := filepath.Join(dbPath, "facts", indexBuildRemindStamp)
	old := time.Now().Add(-25 * time.Hour)
	if err := os.Chtimes(stamp, old, old); err != nil {
		t.Fatal(err)
	}
	if got := indexBuildReminder(); !strings.Contains(got, indexBuildCmd) {
		t.Errorf("first reminder in a day = %q, want the command", got)
	}
	if got := indexBuildReminder(); got != "" {
		t.Errorf("second reminder the same day = %q, want none", got)
	}
}

// The shmem binary links the QA package, which registers its settings
// with the store: with both ranking stages off the background paths
// leave the old facts, and the moment one is back on they index them.
func TestRankingStagesOff_BackgroundLeavesOldFacts(t *testing.T) {
	dbPath := indexBuildStore(t)
	rewindRankIndex(t, dbPath)
	st, err := store.Open(filepath.Join(dbPath, "facts"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	t.Setenv("SHMEM_QA_RERANK", "off")
	t.Setenv("SHMEM_QA_IDENT_LINKS", "off")
	if _, err := st.IndexRanking(0); err != nil {
		t.Fatal(err)
	}
	if n, _ := st.RankBacklog(); n == 0 {
		t.Fatal("old facts indexed in the background with both ranking stages off")
	}
	t.Setenv("SHMEM_QA_RERANK", "")
	if _, err := st.IndexRanking(0); err != nil {
		t.Fatal(err)
	}
	if n, _ := st.RankBacklog(); n != 0 {
		t.Errorf("backlog %d after the reranker was turned back on, want 0", n)
	}
}

// shmem admin embed finishes a deferred build even when the ranking
// backlog is already empty: it clears the marker, so the old facts are
// not left to wait for a build that has nothing to do.
func TestRunRankIndex_ClearsDeferredWithNoBacklog(t *testing.T) {
	dbPath := indexBuildStore(t)
	setDeferred(t, dbPath)
	if err := runRankIndex(io.Discard, dbPath); err != nil {
		t.Fatal(err)
	}
	if deferred, e := deferredState(t, dbPath); deferred || !e.Empty() {
		t.Errorf("deferred %v, left %+v; want the marker cleared", deferred, e)
	}
}
