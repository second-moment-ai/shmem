package llm

import (
	"os"
	"testing"
)

// resetEmbedderCache isolates a test from embedders other tests built.
func resetEmbedderCache(t *testing.T) {
	t.Helper()
	reset := func() {
		embedderMu.Lock()
		embedderCache = map[string]Embedder{}
		embedderErrs = map[string]error{}
		embedderMu.Unlock()
		embedFailMu.Lock()
		embedFails = map[string]error{}
		embedFailMu.Unlock()
	}
	reset()
	t.Cleanup(reset)
}

// The cache exists because shmem treats disk as ground truth: a long-running
// shmem-mcp builds a fresh MemoryDB per operation, so a per-DB embedder would
// load a ~123 MB model every time and never free it — Embedder has no Close,
// and MemoryDB.Close only closes the Store.
func TestEmbedderFromEnvReusesOneInstance(t *testing.T) {
	resetEmbedderCache(t)
	t.Setenv("SHMEM_EMBED_PROVIDER", "potion")
	t.Setenv("SHMEM_EMBED_MODEL", "potion-retrieval-32M")

	first := EmbedderFromEnv()
	if first == nil {
		t.Fatal("expected an embedder for the potion provider")
	}
	for i := 0; i < 5; i++ {
		again := EmbedderFromEnv()
		if again != first {
			t.Fatalf("call %d returned a different embedder; every MemoryDB would load its own model", i+2)
		}
	}
}

// Vectors are persisted under ModelID, so handing back a cached embedder from
// a different vector space would corrupt the index rather than merely slow it
// down. That makes the cache key load-bearing, not an optimization detail.
func TestEmbedderCacheKeyedByModel(t *testing.T) {
	resetEmbedderCache(t)
	t.Setenv("SHMEM_EMBED_PROVIDER", "potion")

	t.Setenv("SHMEM_EMBED_MODEL", "potion-retrieval-32M")
	retrieval := EmbedderFromEnv()
	t.Setenv("SHMEM_EMBED_MODEL", "potion-base-8m")
	base := EmbedderFromEnv()

	if retrieval == nil || base == nil {
		t.Fatal("expected both models to resolve")
	}
	if retrieval == base {
		t.Fatal("two different models shared one embedder — persisted vectors would mix spaces")
	}
	if retrieval.ModelID() == base.ModelID() {
		t.Fatalf("both report ModelID %q, so persisted vectors would not be re-embedded on switch",
			retrieval.ModelID())
	}

	// And switching back must not rebuild.
	t.Setenv("SHMEM_EMBED_MODEL", "potion-retrieval-32M")
	if again := EmbedderFromEnv(); again != retrieval {
		t.Fatal("switching back to a previously used model rebuilt the embedder")
	}
}

// Embedding stays OFF unless SHMEM_EMBED_MODEL is set, and that is a decision
// rather than an oversight: the index is worth real accuracy, but it costs
// ~123 MB resident and ~41 ms on the first recall of a process, and nobody has
// yet watched it under real usage long enough to say that trade is right for
// everyone by default. Turning it on is a change to make after measuring, not
// before.
//
// The write path is not the reason. Insert only embeds once the index is
// built, and building happens on first recall, so `shmem add` and the capture
// hooks pay nothing either way: 200 inserts measured 28.1 ms with embedding
// off and 25.3 ms with it on.
func TestEmbeddingIsOffByDefault(t *testing.T) {
	resetEmbedderCache(t)
	os.Unsetenv("SHMEM_EMBED_MODEL")
	if e := EmbedderFromEnv(); e != nil {
		t.Fatalf("embedding must stay opt-in; got %T", e)
	}

	// Setting only the provider is not opting in. Someone who exports
	// SHMEM_EMBED_PROVIDER expecting it to be enough should get the documented
	// default, not a silently enabled index.
	t.Setenv("SHMEM_EMBED_PROVIDER", "potion")
	if e := EmbedderFromEnv(); e != nil {
		t.Fatalf("provider alone must not enable embedding; got %T", e)
	}
}

// An unusable configuration is cached as nil on purpose. The cause — a bad
// provider name, a missing key — does not change within a process, and
// re-resolving per operation would print the same warning on every recall.
func TestUnsupportedProviderCachedAsNil(t *testing.T) {
	resetEmbedderCache(t)
	t.Setenv("SHMEM_EMBED_PROVIDER", "anthropic")
	t.Setenv("SHMEM_EMBED_MODEL", "something")

	if e := EmbedderFromEnv(); e != nil {
		t.Fatalf("anthropic has no embeddings API; want nil, got %T", e)
	}

	embedderMu.Lock()
	n := len(embedderCache)
	embedderMu.Unlock()
	if n != 1 {
		t.Errorf("want the nil result cached (1 entry), got %d — the warning would repeat per operation", n)
	}
}
