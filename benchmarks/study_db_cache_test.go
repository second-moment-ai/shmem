package benchmarks

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
)

// --- Study store cache (STUDY_DB_CACHE) ---
//
// Every study run builds one store per question before asking anything. For a
// tight prompt loop over a fixed id list that build is paid again on every
// run, for stores whose contents cannot have changed. STUDY_DB_CACHE keeps
// them between runs:
//
//	<STUDY_DB_CACHE>/<corpus sha256, first 12 hex>/turnids/<embedder label>/<question_id>/
//
// The key is the corpus and the embedder, and nothing else, because those are
// the only inputs that change what is on disk:
//
//   - The corpus decides the facts. The digest covers the whole file, which is
//     coarser than one question's haystack but cannot miss an edit.
//   - The embedder decides the vectors. They are written into the store on the
//     first recall that needs them and persisted there, so a store opened
//     under an embedder accumulates that embedder's vectors. Keying on it
//     keeps a keyword-only store free of vectors and keeps two embedders, or
//     one model name served by two providers, from sharing a store.
//
// Fusion mode (SHMEM_BENCH_FUSION), the temporal toggle
// (SHMEM_BENCH_NO_TEMPORAL) and the retrieval budgets are deliberately NOT in
// the key. They are query-time: benchMemoryConfig is passed to NewMemoryDB on
// every open, budgets are arguments to Recall, and the temporal index is built
// in memory. Only db.json records the build-time config, and only db.Load
// reads it, which the harness never calls. Keying on them would rebuild
// identical stores for every arm of an ablation.

const studyDBCacheEnv = "STUDY_DB_CACHE"

// studyDBCacheRoot returns the cache root, or "" when STUDY_DB_CACHE is unset.
//
// A root inside benchmarks/results/ is refused for the same reason the trace
// directory is: that tree is committed, and a store holds the corpus verbatim.
func studyDBCacheRoot() (string, error) {
	dir := os.Getenv(studyDBCacheEnv)
	if dir == "" {
		return "", nil
	}
	if inResultsTree(dir) {
		return "", fmt.Errorf("%s=%s is inside benchmarks/results/.\n"+
			"That tree is committed, and every cached store holds its question's\n"+
			"haystack verbatim. Use a directory outside the repository.", studyDBCacheEnv, dir)
	}
	return dir, nil
}

// embedderCacheLabel names the embedder a store's vectors come from, as one
// path component: "none" for keyword-only, else "<provider>-<model>".
func embedderCacheLabel(provider, model string) string {
	if model == "" {
		return "none"
	}
	return safeFileName(strings.ToLower(provider) + "-" + model)
}

// studyCacheKeyDir is the directory under root that holds this corpus's
// stores for the embedder the environment selects. It reads only the
// embedder's environment, never the query-time knobs (see the comment above).
func studyCacheKeyDir(root, corpusDigest string) string {
	short := corpusDigest
	if len(short) > 12 {
		short = short[:12]
	}
	model := os.Getenv("SHMEM_EMBED_MODEL")
	provider := ""
	if model != "" {
		provider = llm.EmbedProviderFromEnv()
	}
	// "turnids": stores built with the replay's turn-keyed fact ids
	// (buildDBForItem). Stores from before had random ids, so their ranking
	// ties break differently; they must not be reused.
	return filepath.Join(root, short, "turnids", embedderCacheLabel(provider, model))
}

// studyStoreDir is one question's store under a key directory. Keyed by
// question id, never by position, so a different id list cannot alias one
// question's store onto another's.
func studyStoreDir(keyDir, questionID string) string {
	return filepath.Join(keyDir, safeFileName(questionID))
}

type storeCacheStats struct {
	Opened int
	Built  int
}

// buildOrOpenAllDBs prepares a store per question: built into temp dirs that
// vanish with the test, or, with STUDY_DB_CACHE set, opened from the cache
// and built into it only when missing.
func buildOrOpenAllDBs(t *testing.T, items []longMemEvalItem) []prebuiltDB {
	t.Helper()
	root, err := studyDBCacheRoot()
	if err != nil {
		t.Fatal(err)
	}

	if root == "" {
		t.Logf("Pre-building %d MemoryDBs...", len(items))
		dbs, _ := buildOrOpenStores(t, items, func(longMemEvalItem) (string, bool) {
			return t.TempDir(), false
		})
		t.Logf("Store cache: off (temp dirs)")
		return dbs
	}

	if loadedCorpus.Digest == "" {
		t.Fatalf("%s is set but no corpus digest was recorded; the cache cannot be keyed", studyDBCacheEnv)
	}
	keyDir := studyCacheKeyDir(root, loadedCorpus.Digest)
	t.Logf("Preparing %d MemoryDBs under %s...", len(items), keyDir)
	start := time.Now()
	dbs, stats := buildOrOpenStores(t, items, func(item longMemEvalItem) (string, bool) {
		return studyStoreDir(keyDir, item.QuestionID), true
	})
	t.Logf("Store cache: %s (%d opened, %d built, %.1fs)",
		keyDir, stats.Opened, stats.Built, time.Since(start).Seconds())
	return dbs
}

// buildOrOpenStores is buildOrOpenAllDBs with the directory choice injected.
// dirFor returns a question's store directory and whether it is a cache entry
// (reused when present, built atomically when not) or a fresh temp dir.
func buildOrOpenStores(t *testing.T, items []longMemEvalItem,
	dirFor func(longMemEvalItem) (string, bool)) ([]prebuiltDB, storeCacheStats) {
	t.Helper()
	start := time.Now()
	var stats storeCacheStats

	dbs := make([]prebuiltDB, len(items))
	for i, item := range items {
		dir, cached := dirFor(item)
		var n int
		switch {
		case !cached:
			n = buildStudyStore(t, item, dir)
			stats.Built++
		case storeAlreadyBuilt(dir):
			var err error
			if n, err = checkCachedStore(dir, item); err != nil {
				t.Fatal(err)
			}
			stats.Opened++
		default:
			n = buildIntoCache(t, item, dir)
			stats.Built++
		}
		dbs[i] = prebuiltDB{DBPath: dir, NumFacts: n}

		if (i+1)%100 == 0 {
			t.Logf("  built %d/%d DBs (%.1fs)", i+1, len(items), time.Since(start).Seconds())
		}
	}

	t.Logf("  built %d DBs in %.1fs", len(items), time.Since(start).Seconds())
	return dbs, stats
}

// buildStudyStore builds a question's store in dir and closes it.
func buildStudyStore(t *testing.T, item longMemEvalItem, dir string) int {
	t.Helper()
	memDB, n, _ := buildDBForItem(t, item, dir)
	defer memDB.Close()
	if err := memDB.Save(); err != nil {
		t.Fatalf("Save %s: %v", item.QuestionID, err)
	}
	return n
}

// buildIntoCache builds a question's store beside its cache slot and renames
// it into place, so an interrupted build never leaves a half-filled store
// where the next run would find it. A killed run can leave a
// "<question_id>.partial-*" directory behind; it is never read and is safe to
// delete.
func buildIntoCache(t *testing.T, item longMemEvalItem, dir string) int {
	t.Helper()
	parent := filepath.Dir(dir)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		t.Fatalf("store cache %s: %v", parent, err)
	}
	tmp, err := os.MkdirTemp(parent, filepath.Base(dir)+".partial-*")
	if err != nil {
		t.Fatalf("store cache %s: %v", parent, err)
	}
	defer os.RemoveAll(tmp) // a no-op once the rename succeeds

	n := buildStudyStore(t, item, tmp)
	if err := os.Rename(tmp, dir); err != nil {
		// A concurrent run over the same cache may have finished this
		// question first. Its store is as good as ours; use it.
		if storeAlreadyBuilt(dir) {
			if n, err = checkCachedStore(dir, item); err != nil {
				t.Fatal(err)
			}
			return n
		}
		t.Fatalf("store cache: move %s into place: %v", dir, err)
	}
	return n
}

// checkCachedStore opens a cached store and checks it holds exactly the
// question's turns. A mismatch means a store built from a different haystack,
// or one inserted twice; either would quietly measure something else, so it is
// an error, not a rebuild: deleting a cache entry is the operator's call.
func checkCachedStore(dir string, item longMemEvalItem) (int, error) {
	memDB, err := db.NewMemoryDB(dir, llm.NewMockLLM(), benchMemoryConfig())
	if err != nil {
		return 0, fmt.Errorf("open cached store %s: %w", dir, err)
	}
	defer memDB.Close()
	n, err := memDB.Len()
	if err != nil {
		return 0, fmt.Errorf("cached store %s: %w", dir, err)
	}
	if want := expectedFactCount(item); n != want {
		return n, fmt.Errorf("cached store %s holds %d facts, but question %s has %d turns.\n"+
			"The store is stale (built from a different haystack, or inserted twice).\n"+
			"Delete %s and rerun; it will be rebuilt.", dir, n, item.QuestionID, want, dir)
	}
	return n, nil
}

// --- Tests ---

func cacheTestItem(id string, turns int) longMemEvalItem {
	session := make([]lmeTurn, turns)
	for i := range session {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		session[i] = lmeTurn{Role: role, Content: fmt.Sprintf("turn %d about the deploy", i)}
	}
	return longMemEvalItem{
		QuestionID:         id,
		QuestionType:       "single-session-user",
		Question:           "When is the deploy?",
		HaystackSessionIDs: []string{"s-1"},
		HaystackDates:      []string{"2026/01/15 (Thu) 09:00"},
		HaystackSessions:   [][]lmeTurn{session},
	}
}

func TestStudyDBCacheKeyIncludesCorpusAndEmbedder(t *testing.T) {
	const corpusA = "d6f21ea9d60a0d56f34a05b609c79c88a451d2ae03597821ea3d5a9678c3a442"
	const corpusB = "821a2034d219ab45846873dd14c14f12cfe7776e73527a483f9dac095d38620c"
	root := filepath.Join("cache-root")
	t.Setenv("SHMEM_EMBED_MODEL", "")
	t.Setenv("SHMEM_EMBED_PROVIDER", "")

	keyword := studyCacheKeyDir(root, corpusA)
	if want := filepath.Join(root, "d6f21ea9d60a", "turnids", "none"); keyword != want {
		t.Errorf("keyword-only key = %s, want %s", keyword, want)
	}
	if other := studyCacheKeyDir(root, corpusB); other == keyword {
		t.Errorf("two corpora share the key %s", other)
	}

	// Query-time knobs must not move the key: every arm of an ablation
	// reuses the same stores.
	t.Setenv("SHMEM_BENCH_FUSION", "rrf")
	t.Setenv("SHMEM_BENCH_NO_TEMPORAL", "1")
	t.Setenv("SHMEM_BENCH_TYPE_BUDGETS", "1")
	t.Setenv("SHMEM_TEST_RETRIEVAL_ARM", "narrow+session")
	if got := studyCacheKeyDir(root, corpusA); got != keyword {
		t.Errorf("query-time knobs moved the key: %s, want %s", got, keyword)
	}

	t.Setenv("SHMEM_EMBED_PROVIDER", "potion")
	t.Setenv("SHMEM_EMBED_MODEL", "potion-retrieval-32M")
	potion := studyCacheKeyDir(root, corpusA)
	if want := filepath.Join(root, "d6f21ea9d60a", "turnids", "potion-potion-retrieval-32M"); potion != want {
		t.Errorf("potion key = %s, want %s", potion, want)
	}

	// Same model name, different provider: different vectors, different key.
	t.Setenv("SHMEM_EMBED_PROVIDER", "ollama")
	if got := studyCacheKeyDir(root, corpusA); got == potion {
		t.Errorf("two providers share the key %s", got)
	}

	if got := embedderCacheLabel("openai", "org/model:v1"); strings.ContainsAny(got, `/\:`) {
		t.Errorf("embedder label %q is not a single path component", got)
	}
	if got := studyStoreDir(keyword, "../escape"); filepath.Dir(got) != keyword {
		t.Errorf("question id escaped the key dir: %s", got)
	}
}

func TestStudyDBCacheRefusesResultsTree(t *testing.T) {
	t.Setenv(studyDBCacheEnv, "")
	if root, err := studyDBCacheRoot(); root != "" || err != nil {
		t.Errorf("unset: got (%q, %v), want off", root, err)
	}

	t.Setenv(studyDBCacheEnv, filepath.Join("results", "store-cache"))
	if _, err := studyDBCacheRoot(); err == nil {
		t.Error("a cache inside benchmarks/results/ was accepted")
	}

	dir := t.TempDir()
	t.Setenv(studyDBCacheEnv, dir)
	if root, err := studyDBCacheRoot(); root != dir || err != nil {
		t.Errorf("temp dir: got (%q, %v), want (%q, nil)", root, err, dir)
	}
}

func TestBuildOrOpenAllDBsReusesStore(t *testing.T) {
	t.Setenv("SHMEM_EMBED_MODEL", "")
	keyDir := studyCacheKeyDir(t.TempDir(), "0123456789abcdef")
	item := cacheTestItem("q-cache-1", 3)
	dirFor := func(it longMemEvalItem) (string, bool) { return studyStoreDir(keyDir, it.QuestionID), true }

	cold, stats := buildOrOpenStores(t, []longMemEvalItem{item}, dirFor)
	if stats != (storeCacheStats{Built: 1}) {
		t.Fatalf("cold: %+v, want 1 built", stats)
	}
	if cold[0].NumFacts != 3 {
		t.Fatalf("cold: %d facts, want 3", cold[0].NumFacts)
	}
	dbFile := filepath.Join(cold[0].DBPath, "facts", "shmem.db")
	before, err := os.Stat(dbFile)
	if err != nil {
		t.Fatalf("built store has no %s: %v", dbFile, err)
	}

	warm, stats := buildOrOpenStores(t, []longMemEvalItem{item}, dirFor)
	if stats != (storeCacheStats{Opened: 1}) {
		t.Fatalf("warm: %+v, want 1 opened", stats)
	}
	if warm[0] != cold[0] {
		t.Errorf("warm = %+v, want %+v", warm[0], cold[0])
	}
	// Opened, not re-inserted: the store still holds three facts, not six.
	if n, err := checkCachedStore(warm[0].DBPath, item); err != nil || n != 3 {
		t.Errorf("after warm open: %d facts, %v", n, err)
	}
	if after, err := os.Stat(dbFile); err != nil || after.Size() != before.Size() {
		t.Errorf("store changed size on reopen: %d -> %v (%v)", before.Size(), after, err)
	}

	// Nothing but the store itself is left in the key dir: no partial builds.
	entries, err := os.ReadDir(keyDir)
	if err != nil || len(entries) != 1 || entries[0].Name() != "q-cache-1" {
		t.Errorf("key dir holds %v (%v), want only q-cache-1", entries, err)
	}
}

func TestStudyDBCacheDetectsStaleStore(t *testing.T) {
	t.Setenv("SHMEM_EMBED_MODEL", "")
	dir := studyStoreDir(t.TempDir(), "q-stale")
	buildIntoCache(t, cacheTestItem("q-stale", 3), dir)

	if _, err := checkCachedStore(dir, cacheTestItem("q-stale", 3)); err != nil {
		t.Fatalf("matching store rejected: %v", err)
	}
	// The corpus changed under the cache: the question now has four turns.
	_, err := checkCachedStore(dir, cacheTestItem("q-stale", 4))
	if err == nil {
		t.Fatal("a store with 3 facts was accepted for a 4-turn question")
	}
	if msg := err.Error(); !strings.Contains(msg, dir) || !strings.Contains(msg, "Delete") {
		t.Errorf("stale-store error should name the directory and say to delete it: %s", msg)
	}
}
