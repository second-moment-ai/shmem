package cli

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/types"
)

// unifiedImportSink batches imports from multiple source-projects (Claude
// dirs, Cursor workspaces, Codex sessions, GitHub repos) into the single
// unified shmem DB. Dedup (importDedup) is global across all
// source-projects, so repeat imports, sessions the hooks already captured,
// and accidental cross-source duplicates are no-ops.
//
// Lifecycle:
//
//	sink, dbPath, err := openUnifiedImportSink(dryRun)
//	defer sink.Close()
//	for each source-project:
//	    new, dupes, err := sink.AddBatch(projectTag, facts, dryRun)
//	sink.Close()  // Save() once on real runs; no-op on dry-run
type unifiedImportSink struct {
	memDB *db.MemoryDB // nil on dry-run
	dedup *importDedup

	// insert writes a batch; memDB.InsertBatch unless pushToAccount
	// routed it through hosted sync. closeSync releases that route.
	insert    func([]types.Fact) ([]types.FactID, error)
	closeSync func()
}

// openUnifiedImportSink opens the unified DB and seeds the dedup set from
// existing facts. On dry-run the DB handle is closed before returning (and
// not opened at all if the DB doesn't yet exist, so we don't materialize a
// fresh DB as a dry-run side effect). Either way the dedup set is seeded
// from whatever facts are already on disk — that way `would import N facts`
// reflects what the real run would actually persist against the current DB
// state, not the pre-dedup raw count.
// Returns the resolved DB path so importers can show users where the data
// is going.
func openUnifiedImportSink(dryRun bool) (*unifiedImportSink, string, error) {
	return openImportSink(dryRun, "")
}

// openKeyedImportSink is openUnifiedImportSink for an importer whose every
// fact carries an import key starting with keyPrefix, and that dedups by
// key alone. It seeds dedup from those keys rather than every fact's
// content, so a capture job that runs every few minutes pays for its
// keys, not the whole store.
func openKeyedImportSink(dryRun bool, keyPrefix string) (*unifiedImportSink, string, error) {
	return openImportSink(dryRun, keyPrefix)
}

func openImportSink(dryRun bool, keyPrefix string) (*unifiedImportSink, string, error) {
	dbPath := projects.GetActiveDBPath()
	if dryRun && !unifiedDBExists(dbPath) {
		// Fresh root: nothing to seed; don't create the DB as a dry-run side effect.
		return &unifiedImportSink{dedup: newImportDedup()}, dbPath, nil
	}
	memDB, err := db.Open(dbPath, llm.NewMockLLM(), nil)
	if err != nil {
		return nil, dbPath, fmt.Errorf("open unified db at %s: %w", dbPath, err)
	}
	var dedup *importDedup
	if keyPrefix != "" {
		dedup, err = loadImportKeys(memDB, keyPrefix)
	} else {
		dedup, err = loadImportDedup(memDB)
	}
	if err != nil {
		memDB.Close()
		return nil, dbPath, fmt.Errorf("build dedup set: %w", err)
	}
	if dryRun {
		// Close immediately; dry-run never writes.
		memDB.Close()
		return &unifiedImportSink{dedup: dedup}, dbPath, nil
	}
	return &unifiedImportSink{memDB: memDB, dedup: dedup, insert: memDB.InsertBatch}, dbPath, nil
}

// pushToAccount routes this sink's writes through hosted sync, so they
// queue for push to the signed-in account as a hook's capture does. An
// install-time import of past sessions doesn't need it (login uploads
// the store), but an importer that is a capture path does: without it,
// a machine whose only capture is a periodic import never reaches the
// account. A no-op on a dry-run sink or a machine with no remote.
func (s *unifiedImportSink) pushToAccount() {
	if s.memDB == nil || s.closeSync != nil {
		return
	}
	synced, closer := openHostedSync(s.memDB)
	if synced == nil {
		return
	}
	s.insert, s.closeSync = synced.InsertBatch, closer
}

// AddBatch inserts (and dedupes) facts for one source-project, tagging any
// untagged fact with projectTag. Returns (newlyImported, deduplicated).
// On a dry-run sink this only updates the dedup set and returns counts;
// nothing is written.
func (s *unifiedImportSink) AddBatch(projectTag string, facts []types.Fact, dryRun bool) (int, int, error) {
	var unique []types.Fact
	dupes := 0
	// kept maps a skipped fact's id to the id of the fact it duplicates,
	// so a child in the same batch that links to the skipped one (a
	// snapshot's parent_fact_id, remapped to the batch's ids) links to the
	// fact that is actually stored.
	kept := map[types.FactID]types.FactID{}
	for _, f := range facts {
		if id, dup := s.dedup.match(f); dup {
			dupes++
			if id != "" && f.ID != "" {
				kept[f.ID] = id
			}
			continue
		}
		if f.Project == "" {
			f.Project = projectTag
		}
		unique = append(unique, f)
	}
	if len(kept) > 0 {
		for _, f := range unique {
			if p, ok := f.Metadata[types.MetaParentFactID]; ok {
				if id, ok := kept[types.FactID(p)]; ok {
					f.Metadata[types.MetaParentFactID] = string(id)
				}
			}
		}
	}
	if dryRun || len(unique) == 0 {
		return len(unique), dupes, nil
	}
	const batchSize = 5000
	for i := 0; i < len(unique); i += batchSize {
		end := i + batchSize
		if end > len(unique) {
			end = len(unique)
		}
		if _, err := s.insert(unique[i:end]); err != nil {
			return 0, dupes, fmt.Errorf("batch insert (project=%s): %w", projectTag, err)
		}
	}
	return len(unique), dupes, nil
}

// Counts returns the unified-DB project tag → fact-count map. Used by
// importers to drive the post-import orientation hint, which should source
// project candidates from the unified DB rather than the legacy
// projects.ListProjects() registry. Returns an empty map on a dry-run sink
// or on query error (orientation is best-effort).
func (s *unifiedImportSink) Counts() map[string]int {
	if s.memDB == nil {
		return map[string]int{}
	}
	counts, err := s.memDB.Store.FactCountsByProject()
	if err != nil {
		return map[string]int{}
	}
	return counts
}

// Close saves and closes the underlying MemoryDB. Safe to call on a
// dry-run sink (no-op).
func (s *unifiedImportSink) Close() error {
	if s.memDB == nil {
		return nil
	}
	if s.closeSync != nil {
		s.closeSync()
		s.closeSync = nil
	}
	saveErr := s.memDB.Save()
	closeErr := s.memDB.Close()
	s.memDB = nil // closed: a later Close is a no-op
	if saveErr != nil {
		return saveErr
	}
	return closeErr
}

// unifiedDBExists reports whether a unified shmem.db already lives at the
// canonical path (<root>/facts/shmem.db). Used to keep a dry-run read-only on
// a fresh install rather than creating the DB as a side effect.
func unifiedDBExists(unifiedPath string) bool {
	_, err := os.Stat(filepath.Join(unifiedPath, "facts", "shmem.db"))
	return err == nil
}
