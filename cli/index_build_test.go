package cli

import (
	"bytes"
	"database/sql"
	"io"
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
		name          string
		est           store.UpgradeEstimate
		yes, terminal bool
		want          indexBuildAction
	}{
		{"nothing to build", store.UpgradeEstimate{}, false, true, indexBuildNothing},
		{"nothing to build, --yes", store.UpgradeEstimate{}, true, true, indexBuildNothing},
		{"20 min on a terminal builds", est(20 * time.Minute), false, true, indexBuildNow},
		{"50 s builds without a terminal", est(50 * time.Second), false, false, indexBuildNow},
		{"1 min without a terminal goes to the background", est(time.Minute), false, false, indexBuildBackground},
		{"10 min without a terminal goes to the background", est(10 * time.Minute), false, false, indexBuildBackground},
		{"10 min with --yes builds", est(10 * time.Minute), true, false, indexBuildNow},
	} {
		if got := decideIndexBuild(c.est, c.yes, c.terminal); got != c.want {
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

// fakeIndexBuild makes the build's estimate d long and says whether there
// is a terminal. It returns the facts directories background builds were
// started for.
func fakeIndexBuild(t *testing.T, d time.Duration, terminal bool) *[]string {
	t.Helper()
	var spawned []string
	pe, pt, ps := indexBuildEstimate, indexBuildTerminal, indexBuildSpawn
	t.Cleanup(func() { indexBuildEstimate, indexBuildTerminal, indexBuildSpawn = pe, pt, ps })
	indexBuildEstimate = func(st *store.FactStore, calibrate bool) (store.UpgradeEstimate, error) {
		e, err := st.EstimateUpgrade(false)
		if e.Empty() {
			return e, err
		}
		return store.UpgradeEstimate{RankFacts: 1_000_000, RankPerFact: d / 1_000_000}, err
	}
	indexBuildTerminal = func() bool { return terminal }
	indexBuildSpawn = func(dir string) { spawned = append(spawned, dir) }
	return &spawned
}

// buildLeft reads the build left and whether the user turned it off.
func buildLeft(t *testing.T, dbPath string) (store.UpgradeEstimate, bool) {
	t.Helper()
	st, err := store.Open(filepath.Join(dbPath, "facts"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	e, err := st.EstimateUpgrade(false)
	if err != nil {
		t.Fatal(err)
	}
	never, err := st.RankBuildNever()
	if err != nil {
		t.Fatal(err)
	}
	return e, never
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

// On a terminal the command builds in the foreground, however long the
// estimate: it never asks or defers.
func TestRunIndexBuild_TerminalBuildsNow(t *testing.T) {
	dbPath := indexBuildStore(t)
	rewindRankIndex(t, dbPath)
	spawned := fakeIndexBuild(t, 20*time.Minute, true)
	var out bytes.Buffer
	if err := runIndexBuild(&out, dbPath, indexBuildOpts{}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"about 20 minutes", "Building now", "hooks may be slow", "Index build done"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}
	if e, _ := buildLeft(t, dbPath); !e.Empty() || len(*spawned) != 0 {
		t.Errorf("after the build: left %+v, background builds %v; want built in the foreground", e, *spawned)
	}
}

// Without a terminal (or with install --yes) a build of a minute or more
// is started in the background, and the command says so; a shorter one,
// or --yes, builds in the foreground.
func TestRunIndexBuild_LongNonInteractiveGoesToBackground(t *testing.T) {
	for _, o := range []indexBuildOpts{{}, {noPrompt: true}} {
		dbPath := indexBuildStore(t)
		rewindRankIndex(t, dbPath)
		spawned := fakeIndexBuild(t, 2*time.Minute, o.noPrompt)
		var out bytes.Buffer
		if err := runIndexBuild(&out, dbPath, o); err != nil {
			t.Fatal(err)
		}
		want, _ := filepath.Abs(filepath.Join(dbPath, "facts"))
		if len(*spawned) != 1 || (*spawned)[0] != want {
			t.Errorf("%+v: background builds %v, want [%s]", o, *spawned, want)
		}
		for _, want := range []string{"about 2 minutes", "in the background", indexBuildCmd} {
			if !strings.Contains(out.String(), want) {
				t.Errorf("%+v: output lacks %q:\n%s", o, want, out.String())
			}
		}
	}
	for _, c := range []struct {
		d   time.Duration
		yes bool
	}{{30 * time.Second, false}, {20 * time.Minute, true}} {
		dbPath := indexBuildStore(t)
		rewindRankIndex(t, dbPath)
		spawned := fakeIndexBuild(t, c.d, false)
		if err := runIndexBuild(io.Discard, dbPath, indexBuildOpts{yes: c.yes}); err != nil {
			t.Fatal(err)
		}
		if e, _ := buildLeft(t, dbPath); !e.Empty() || len(*spawned) != 0 {
			t.Errorf("%s, --yes %v, no terminal: left %+v, background builds %v; want built in the foreground", c.d, c.yes, e, *spawned)
		}
	}
}

// install and upgrade start the build in the background with one line,
// and print nothing when there is nothing to build.
func TestRunIndexBuild_AutoStartsBackground(t *testing.T) {
	dbPath := indexBuildStore(t)
	spawned := fakeIndexBuild(t, 20*time.Minute, true)
	var out bytes.Buffer
	if err := runIndexBuild(&out, dbPath, indexBuildOpts{auto: true}); err != nil {
		t.Fatal(err)
	}
	if out.Len() != 0 || len(*spawned) != 0 {
		t.Errorf("nothing to build: printed %q, background builds %v; want nothing", out.String(), *spawned)
	}
	if err := runIndexBuild(&out, filepath.Join(t.TempDir(), "none"), indexBuildOpts{auto: true}); err != nil || out.Len() != 0 {
		t.Errorf("no store: %v, %q; want nothing", err, out.String())
	}

	rewindRankIndex(t, dbPath)
	if err := runIndexBuild(&out, dbPath, indexBuildOpts{auto: true}); err != nil {
		t.Fatal(err)
	}
	if len(*spawned) != 1 || strings.Count(strings.TrimSpace(out.String()), "\n") != 0 || !strings.Contains(out.String(), "in the background") {
		t.Errorf("background builds %v, output %q; want one started and one line", *spawned, out.String())
	}
	if e, _ := buildLeft(t, dbPath); e.Empty() {
		t.Error("install built in the foreground")
	}
}

// --never keeps install and upgrade from starting the build; they print
// one line instead. Running the command still builds, and clears it.
func TestIndexBuild_Never(t *testing.T) {
	dbPath := indexBuildStore(t)
	rewindRankIndex(t, dbPath)
	spawned := fakeIndexBuild(t, 20*time.Minute, true)
	if err := neverIndexBuild(io.Discard, dbPath); err != nil {
		t.Fatal(err)
	}
	if _, never := buildLeft(t, dbPath); !never {
		t.Fatal("--never not recorded")
	}
	var out bytes.Buffer
	if err := runIndexBuild(&out, dbPath, indexBuildOpts{auto: true}); err != nil {
		t.Fatal(err)
	}
	if len(*spawned) != 0 || strings.Count(strings.TrimSpace(out.String()), "\n") != 0 || !strings.Contains(out.String(), "you chose never") || !strings.Contains(out.String(), indexBuildCmd) {
		t.Errorf("install/upgrade after never: background builds %v, output %q; want none and one line", *spawned, out.String())
	}
	if err := runIndexBuild(io.Discard, dbPath, indexBuildOpts{}); err != nil {
		t.Fatal(err)
	}
	if e, never := buildLeft(t, dbPath); never || !e.Empty() {
		t.Errorf("after an explicit build: never %v, left %+v; want built and never cleared", never, e)
	}
}

// Never, or both ranking stages off, holds back only the ranking index:
// with session tracking unfinished, install and upgrade start the
// background drain for it, and say so.
func TestIndexBuild_OptOutStillStartsSessionTracking(t *testing.T) {
	for _, c := range []struct {
		name, why string
		optOut    func(t *testing.T, dbPath string)
	}{
		{"never", "you chose never", func(t *testing.T, dbPath string) {
			if err := neverIndexBuild(io.Discard, dbPath); err != nil {
				t.Fatal(err)
			}
		}},
		{"ranking off", "are off", func(t *testing.T, _ string) {
			t.Setenv("SHMEM_QA_RERANK", "off")
			t.Setenv("SHMEM_QA_IDENT_LINKS", "off")
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			dbPath := indexBuildStore(t)
			rewindRankIndex(t, dbPath)
			spawned := fakeIndexBuild(t, 20*time.Minute, true)
			indexBuildEstimate = func(*store.FactStore, bool) (store.UpgradeEstimate, error) {
				return store.UpgradeEstimate{RankFacts: 1_000_000, SessionFacts: 1_000_000, RankPerFact: time.Microsecond, SessionPerFact: time.Microsecond}, nil
			}
			c.optOut(t, dbPath)
			var out bytes.Buffer
			if err := runIndexBuild(&out, dbPath, indexBuildOpts{auto: true}); err != nil {
				t.Fatal(err)
			}
			if len(*spawned) != 1 || strings.Count(strings.TrimSpace(out.String()), "\n") != 0 ||
				!strings.Contains(out.String(), c.why) || !strings.Contains(out.String(), "session tracking") {
				t.Errorf("install/upgrade with session tracking left: background builds %v, output %q; want one and one line saying so", *spawned, out.String())
			}
		})
	}
}

// With the reranker and identifier links both off nothing reads the
// ranking index: install and upgrade don't start the build.
func TestIndexBuild_RankingStagesOff(t *testing.T) {
	dbPath := indexBuildStore(t)
	rewindRankIndex(t, dbPath)
	t.Setenv("SHMEM_QA_RERANK", "off")
	t.Setenv("SHMEM_QA_IDENT_LINKS", "off")
	spawned := fakeIndexBuild(t, 20*time.Minute, true)
	var out bytes.Buffer
	if err := runIndexBuild(&out, dbPath, indexBuildOpts{auto: true}); err != nil {
		t.Fatal(err)
	}
	if len(*spawned) != 0 || !strings.Contains(out.String(), "SHMEM_QA_RERANK and SHMEM_QA_IDENT_LINKS are off") {
		t.Errorf("background builds %v, output %q; want none and the reason", *spawned, out.String())
	}
	// One stage on is enough to need the index.
	t.Setenv("SHMEM_QA_IDENT_LINKS", "on")
	if err := runIndexBuild(io.Discard, dbPath, indexBuildOpts{auto: true}); err != nil {
		t.Fatal(err)
	}
	if len(*spawned) != 1 {
		t.Errorf("with identifier links on: background builds %v, want one", *spawned)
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

// An explicit run ends a never even when it doesn't finish in the
// foreground, so the background build it hands off to does the old facts.
func TestRunIndexBuild_ExplicitBackgroundEndsNever(t *testing.T) {
	dbPath := indexBuildStore(t)
	rewindRankIndex(t, dbPath)
	spawned := fakeIndexBuild(t, 20*time.Minute, false)
	if err := neverIndexBuild(io.Discard, dbPath); err != nil {
		t.Fatal(err)
	}
	if err := runIndexBuild(io.Discard, dbPath, indexBuildOpts{}); err != nil {
		t.Fatal(err)
	}
	if _, never := buildLeft(t, dbPath); never || len(*spawned) != 1 {
		t.Errorf("never %v, background builds %v; want never cleared and one build started", never, *spawned)
	}
}
