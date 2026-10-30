package store

import (
	"database/sql"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/second-moment-ai/shmem/internal/types"
)

// Embedding vectors live in sqlite-vec vec0 tables, one per model (each
// model fixes its own dimension), and nearest-neighbour search runs inside
// SQLite. Nothing is loaded into memory: a recall reads only the chunks of
// vectors it searches.
//
//	vec_models(model, tbl, dim)
//	vec_<n>(rid INTEGER PRIMARY KEY, wk INTEGER PARTITION KEY,
//	        embedding float[dim], ts_ms INTEGER, +fact_id TEXT)
//
// rid is the fact's rowid. wk (the fact's week since the epoch) partitions
// the table, so a time-windowed search scans only the chunks for the weeks
// the window overlaps; ts_ms then trims the partial weeks at either end.
// fact_id rides along as an auxiliary column, so results need no join.
//
// Vectors are stored at unit length, which makes L2 distance (the metric
// sqlite-vec has SIMD paths for) rank exactly as cosine similarity does:
// for unit vectors, cosine = 1 - d²/2.
//
// A trigger deletes a fact's vectors with the fact, in the same
// transaction, so a vec table never holds a vector for a fact that is gone,
// including when SQLite later reuses that rowid.
//
// A store opened read-only that has no vec table for a model gets one in
// the connection's temp schema instead, filled from the store's older
// `embeddings` rows and from whatever is embedded this run. Searches are the
// same SQL either way.

// vecWeekMs is the width of one vec0 partition.
const vecWeekMs = int64(7 * 24 * time.Hour / time.Millisecond)

// vecMaxK is sqlite-vec's ceiling on k in a KNN query. Larger requests
// (full-scan recall on a small store) score every row instead.
const vecMaxK = 4096

// vecWeek is the partition of a timestamp, floored so pre-1970 times fall
// in the right week. Inserts and queries must use the same function.
func vecWeek(ms int64) int64 {
	if ms >= 0 {
		return ms / vecWeekMs
	}
	return -((-ms + vecWeekMs - 1) / vecWeekMs)
}

type vecTable struct {
	name string // schema-qualified, e.g. main.vec_1 or temp.vec_ro_1
	dim  int
}

func migrateVecModels(db *sql.DB) error {
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS vec_models (
		id    INTEGER PRIMARY KEY,
		model TEXT NOT NULL UNIQUE,
		dim   INTEGER NOT NULL
	)`); err != nil {
		return fmt.Errorf("migrate vec_models: %w", err)
	}
	return nil
}

// vecTableLocked returns model's vec table, or ok=false when there is none
// yet. Caller holds s.mu.
func (s *FactStore) vecTableLocked(model string) (vecTable, bool, error) {
	s.vecMu.Lock()
	t, ok := s.vecTables[model]
	s.vecMu.Unlock()
	if ok {
		return t, true, nil
	}
	var id, dim int
	err := s.db.QueryRow(`SELECT id, dim FROM vec_models WHERE model = ?`, model).Scan(&id, &dim)
	if err == nil {
		t := vecTable{name: fmt.Sprintf("main.vec_%d", id), dim: dim}
		s.cacheVecTable(model, t)
		return t, true, nil
	}
	if !errors.Is(err, sql.ErrNoRows) && !isNoSuchTable(err) {
		return vecTable{}, false, fmt.Errorf("vec table for %s: %w", model, err)
	}
	return vecTable{}, false, nil
}

// ensureVecTableLocked returns model's vec table, creating it for dim if it
// does not exist. A new table takes over the model's rows from the older
// `embeddings` table. Caller holds s.mu for writing.
func (s *FactStore) ensureVecTableLocked(model string, dim int) (vecTable, error) {
	t, ok, err := s.vecTableLocked(model)
	if err != nil || ok {
		return t, err
	}
	if s.readOnly {
		return s.tempVecTableLocked(model, dim)
	}
	tx, err := s.db.Begin()
	if err != nil {
		return vecTable{}, fmt.Errorf("create vec table: begin: %w", err)
	}
	defer tx.Rollback()
	res, err := tx.Exec(`INSERT INTO vec_models (model, dim) VALUES (?, ?)`, model, dim)
	if err != nil {
		return vecTable{}, fmt.Errorf("create vec table: %w", err)
	}
	id, _ := res.LastInsertId()
	name := fmt.Sprintf("vec_%d", id)
	if _, err := tx.Exec(vecTableDDL("main."+name, dim)); err != nil {
		return vecTable{}, fmt.Errorf("create vec table: %w", err)
	}
	if _, err := tx.Exec(fmt.Sprintf(`CREATE TRIGGER IF NOT EXISTS %s_fact_ad AFTER DELETE ON facts BEGIN
		DELETE FROM %s WHERE rid = old.rowid;
	END`, name, name)); err != nil {
		return vecTable{}, fmt.Errorf("create vec table trigger: %w", err)
	}
	t = vecTable{name: "main." + name, dim: dim}
	if err := s.adoptEmbeddingsTx(tx, t, model); err != nil {
		return vecTable{}, err
	}
	if err := tx.Commit(); err != nil {
		return vecTable{}, fmt.Errorf("create vec table: commit: %w", err)
	}
	s.cacheVecTable(model, t)
	return t, nil
}

// tempVecTableLocked is ensureVecTableLocked for a store this process can't
// write: the table lives in the temp schema for this connection's life.
// Caller holds s.mu for writing.
func (s *FactStore) tempVecTableLocked(model string, dim int) (vecTable, error) {
	s.tempVecSeq++
	t := vecTable{name: fmt.Sprintf("temp.vec_ro_%d", s.tempVecSeq), dim: dim}
	if _, err := s.db.Exec(vecTableDDL(t.name, dim)); err != nil {
		return vecTable{}, fmt.Errorf("create temp vec table: %w", err)
	}
	tx, err := s.db.Begin()
	if err != nil {
		return vecTable{}, err
	}
	defer tx.Rollback()
	if err := s.adoptEmbeddingsTx(tx, t, model); err != nil {
		return vecTable{}, err
	}
	if err := tx.Commit(); err != nil {
		return vecTable{}, err
	}
	s.cacheVecTable(model, t)
	return t, nil
}

func (s *FactStore) cacheVecTable(model string, t vecTable) {
	s.vecMu.Lock()
	defer s.vecMu.Unlock()
	if s.vecTables == nil {
		s.vecTables = map[string]vecTable{}
	}
	s.vecTables[model] = t
}

func vecTableDDL(name string, dim int) string {
	return fmt.Sprintf(`CREATE VIRTUAL TABLE %s USING vec0(
		rid INTEGER PRIMARY KEY,
		wk INTEGER PARTITION KEY,
		embedding float[%d],
		ts_ms INTEGER,
		+fact_id TEXT
	)`, name, dim)
}

// adoptEmbeddingsTx copies model's vectors of the right size from the
// pre-vec0 `embeddings` table into t, then (in the main schema) deletes
// them there. Vectors of another size are dropped; their facts read as
// missing and are embedded again.
//
// With fact_times present (every writable store) it runs in SQL, a week at
// a time (see adoptEmbeddingsByWeekTx). A read-only store without
// fact_times goes through Go.
func (s *FactStore) adoptEmbeddingsTx(tx *sql.Tx, t vecTable, model string) error {
	var legacy int
	if err := tx.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = 'embeddings'`).Scan(&legacy); err != nil || legacy == 0 {
		return err
	}
	if !s.noFactTimes {
		if err := adoptEmbeddingsByWeekTx(tx, t, model); err != nil {
			return err
		}
	} else if err := s.adoptEmbeddingsGoTx(tx, t, model); err != nil {
		return err
	}
	if strings.HasPrefix(t.name, "main.") {
		if _, err := tx.Exec(`DELETE FROM embeddings WHERE model = ?`, model); err != nil {
			return fmt.Errorf("adopt embeddings: clear: %w", err)
		}
	}
	return nil
}

// adoptEmbeddingsByWeekTx copies model's legacy vectors one partition at a
// time: an INSERT ... SELECT per week, reading that week's facts through
// fact_times's timestamp index and normalizing with sqlite-vec's
// vec_normalize. Filling each partition's chunks in turn matters: in
// fact-id order (effectively random weeks) a 600k-vector store took 223s to
// adopt; a single ORDER BY ts_ms took 73s but sorted 1.2 GB in memory.
// Week by week is in order without the sort.
func adoptEmbeddingsByWeekTx(tx *sql.Tx, t vecTable, model string) error {
	var lo, hi sql.NullInt64
	if err := tx.QueryRow(`SELECT min(ts_ms), max(ts_ms) FROM fact_times`).Scan(&lo, &hi); err != nil || !lo.Valid {
		return err
	}
	stmt, err := tx.Prepare(fmt.Sprintf(`INSERT INTO %s (rid, wk, embedding, ts_ms, fact_id)
		SELECT f.rowid, ?, vec_normalize(e.vec), t.ts_ms, f.id
		FROM fact_times t
		JOIN facts f ON f.rowid = t.rid
		JOIN embeddings e ON e.fact_id = f.id AND e.model = ?
		WHERE t.ts_ms BETWEEN ? AND ? AND length(e.vec) = ?`, t.name))
	if err != nil {
		return fmt.Errorf("adopt embeddings: prepare: %w", err)
	}
	defer stmt.Close()
	for wk := vecWeek(lo.Int64); wk <= vecWeek(hi.Int64); wk++ {
		if _, err := stmt.Exec(wk, model, wk*vecWeekMs, (wk+1)*vecWeekMs-1, 4*t.dim); err != nil {
			return fmt.Errorf("adopt embeddings: %w", err)
		}
	}
	return nil
}

// adoptEmbeddingsGoTx is adoptEmbeddingsTx for a store without fact_times,
// reading timestamps from the facts themselves.
func (s *FactStore) adoptEmbeddingsGoTx(tx *sql.Tx, t vecTable, model string) error {
	rows, err := tx.Query(`SELECT f.rowid, f.id, f.timestamp, e.vec FROM embeddings e JOIN facts f ON f.id = e.fact_id WHERE e.model = ? AND length(e.vec) = ?`, model, 4*t.dim)
	if err != nil {
		return fmt.Errorf("adopt embeddings: %w", err)
	}
	type row struct {
		rid    int64
		id, ts string
		vec    []float32
	}
	var batch []row
	for rows.Next() {
		var r row
		var blob []byte
		if err := rows.Scan(&r.rid, &r.id, &r.ts, &blob); err != nil {
			rows.Close()
			return fmt.Errorf("adopt embeddings scan: %w", err)
		}
		r.vec = blobToFloat32s(blob)
		batch = append(batch, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("adopt embeddings: %w", err)
	}
	type timed struct {
		row
		ms int64
	}
	var ordered []timed
	for _, r := range batch {
		if ts, err := parseTimestamp(r.ts); err == nil {
			ordered = append(ordered, timed{r, timeMs(ts)})
		}
	}
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].ms < ordered[j].ms })
	ins, err := tx.Prepare(vecInsertSQL(t))
	if err != nil {
		return fmt.Errorf("adopt embeddings: prepare: %w", err)
	}
	defer ins.Close()
	for _, r := range ordered {
		if _, err := ins.Exec(r.rid, vecWeek(r.ms), float32sToBlob(unit(r.vec)), r.ms, r.id); err != nil {
			return fmt.Errorf("adopt embeddings: insert: %w", err)
		}
	}
	return nil
}

func vecInsertSQL(t vecTable) string {
	return fmt.Sprintf(`INSERT INTO %s (rid, wk, embedding, ts_ms, fact_id) VALUES (?, ?, ?, ?, ?)`, t.name)
}

// timeMs is a fact timestamp in the milliseconds fact_times uses (SQLite
// rounds to the nearest millisecond).
func timeMs(t time.Time) int64 {
	return int64(math.Round(float64(t.UnixNano()) / 1e6))
}

// unit returns v scaled to length 1 (v itself if it is all zeros).
func unit(v []float32) []float32 {
	var n float64
	for _, x := range v {
		n += float64(x) * float64(x)
	}
	if n == 0 {
		return v
	}
	s := float32(1 / math.Sqrt(n))
	out := make([]float32, len(v))
	for i, x := range v {
		out[i] = x * s
	}
	return out
}

// PrepareVectors readies model's vec table for vectors of dim, creating it
// if needed, which takes over the model's vectors from the older
// `embeddings` table. Call it before MissingVectorIDs on a store that may
// predate vec tables, or that store's vectors all read as missing.
func (s *FactStore) PrepareVectors(model string, dim int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.ensureVecTableLocked(model, dim)
	return err
}

// VectorDim returns the dimension of model's stored vectors, 0 if it has
// none.
func (s *FactStore) VectorDim(model string) (int, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	t, ok, err := s.vecTableLocked(model)
	if err != nil || !ok {
		return 0, err
	}
	return t.dim, nil
}

// ResetVectors deletes every vector stored for model, so the next save
// starts a fresh table (say, at a new dimension).
func (s *FactStore) ResetVectors(model string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok, err := s.vecTableLocked(model)
	if err != nil || !ok {
		return err
	}
	s.vecMu.Lock()
	delete(s.vecTables, model)
	s.vecMu.Unlock()
	if strings.HasPrefix(t.name, "temp.") {
		_, err := s.db.Exec(`DROP TABLE ` + t.name)
		return err
	}
	bare := strings.TrimPrefix(t.name, "main.")
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, stmt := range []string{
		`DROP TRIGGER IF EXISTS ` + bare + `_fact_ad`,
		`DROP TABLE ` + t.name,
	} {
		if _, err := tx.Exec(stmt); err != nil {
			return fmt.Errorf("reset vectors: %w", err)
		}
	}
	if _, err := tx.Exec(`DELETE FROM vec_models WHERE model = ?`, model); err != nil {
		return fmt.Errorf("reset vectors: %w", err)
	}
	return tx.Commit()
}

// MissingVectorIDs returns the ids of facts with rowid above afterRowID
// (every fact when afterRowID is 0) that have no stored vector for model.
// It reads the facts primary key and the vec table's rowid index.
func (s *FactStore) MissingVectorIDs(model string, afterRowID int64) ([]types.FactID, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	t, ok, err := s.vecTableLocked(model)
	if err != nil {
		return nil, err
	}
	query := `SELECT f.id FROM facts f WHERE f.rowid > ?`
	if ok {
		query += fmt.Sprintf(` AND NOT EXISTS (SELECT 1 FROM %s_rowids r WHERE r.rowid = f.rowid)`, t.name)
	}
	rows, err := s.db.Query(query, afterRowID)
	if err != nil {
		return nil, fmt.Errorf("missing vectors: %w", err)
	}
	defer rows.Close()
	var ids []types.FactID
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("missing vectors scan: %w", err)
		}
		ids = append(ids, types.FactID(id))
	}
	return ids, rows.Err()
}

// MaxRowID returns the highest fact rowid, 0 for an empty store.
func (s *FactStore) MaxRowID() (int64, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var rid sql.NullInt64
	if err := s.db.QueryRow(`SELECT max(rowid) FROM facts`).Scan(&rid); err != nil {
		return 0, fmt.Errorf("max rowid: %w", err)
	}
	return rid.Int64, nil
}

// CountVectors returns how many facts have a stored vector for model.
func (s *FactStore) CountVectors(model string) (int, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	t, ok, err := s.vecTableLocked(model)
	if err != nil || !ok {
		return 0, err
	}
	var n int
	if err := s.db.QueryRow(fmt.Sprintf(`SELECT count(*) FROM %s_rowids`, t.name)).Scan(&n); err != nil {
		return 0, fmt.Errorf("count vectors: %w", err)
	}
	return n, nil
}

// SaveVectors stores vectors for model, replacing any a fact already has.
// Every vector must have the model's dimension (the first save fixes it).
// Facts that no longer exist are skipped.
func (s *FactStore) SaveVectors(model string, vecs map[types.FactID][]float32) error {
	if len(vecs) == 0 {
		return nil
	}
	dim := 0
	for _, v := range vecs {
		dim = len(v)
		break
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	t, err := s.ensureVecTableLocked(model, dim)
	if err != nil {
		return err
	}
	ids := make([]types.FactID, 0, len(vecs))
	for id, v := range vecs {
		if len(v) != t.dim {
			return fmt.Errorf("save vectors: %s has %d dimensions, want %d", id, len(v), t.dim)
		}
		ids = append(ids, id)
	}
	where, err := s.rowTimesLocked(ids)
	if err != nil {
		return err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("save vectors: begin: %w", err)
	}
	defer tx.Rollback()
	del, err := tx.Prepare(fmt.Sprintf(`DELETE FROM %s WHERE rid = ?`, t.name))
	if err != nil {
		return fmt.Errorf("save vectors: prepare: %w", err)
	}
	defer del.Close()
	ins, err := tx.Prepare(vecInsertSQL(t))
	if err != nil {
		return fmt.Errorf("save vectors: prepare: %w", err)
	}
	defer ins.Close()
	// In time order, so each partition's chunks fill in turn (see
	// adoptEmbeddingsTx).
	ids = ids[:0]
	for id := range vecs {
		if _, ok := where[id]; ok {
			ids = append(ids, id)
		}
	}
	sort.Slice(ids, func(i, j int) bool { return where[ids[i]].ms < where[ids[j]].ms })
	for _, id := range ids {
		rt := where[id]
		if _, err := del.Exec(rt.rid); err != nil {
			return fmt.Errorf("save vectors: %w", err)
		}
		if _, err := ins.Exec(rt.rid, vecWeek(rt.ms), float32sToBlob(unit(vecs[id])), rt.ms, string(id)); err != nil {
			return fmt.Errorf("save vectors: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("save vectors: commit: %w", err)
	}
	return nil
}

type rowTime struct {
	rid int64
	ms  int64
}

// rowTimesLocked returns each existing fact's rowid and timestamp in
// milliseconds. Caller holds s.mu.
func (s *FactStore) rowTimesLocked(ids []types.FactID) (map[types.FactID]rowTime, error) {
	out := make(map[types.FactID]rowTime, len(ids))
	for start := 0; start < len(ids); start += 500 {
		chunk := ids[start:min(start+500, len(ids))]
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = string(id)
		}
		rows, err := s.db.Query(`SELECT id, rowid, timestamp FROM facts WHERE id IN (`+placeholders(len(chunk))+`)`, args...)
		if err != nil {
			return nil, fmt.Errorf("vector rows: %w", err)
		}
		for rows.Next() {
			var id, ts string
			var rid int64
			if err := rows.Scan(&id, &rid, &ts); err != nil {
				rows.Close()
				return nil, fmt.Errorf("vector rows scan: %w", err)
			}
			t, err := parseTimestamp(ts)
			if err != nil {
				continue
			}
			out[types.FactID(id)] = rowTime{rid: rid, ms: timeMs(t)}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// DeleteVector removes one fact's vector for model. In the main schema the
// facts delete trigger already does this; this covers temp tables.
func (s *FactStore) DeleteVector(model string, id types.FactID) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok, err := s.vecTableLocked(model)
	if err != nil || !ok {
		return err
	}
	_, err = s.db.Exec(fmt.Sprintf(`DELETE FROM %s WHERE rid IN (SELECT rid FROM %s WHERE fact_id = ?)`, t.name, t.name), string(id))
	if err != nil {
		return fmt.Errorf("delete vector: %w", err)
	}
	return nil
}

// NearestVectors returns up to k facts whose stored vector for model is
// nearest q, best first, scored by cosine similarity. A zero bound in
// since/before is open; the bounds are applied at millisecond resolution,
// a millisecond wide (callers needing the exact window recheck). Facts
// with no positive similarity are left out.
func (s *FactStore) NearestVectors(model string, q []float32, k int, since, before time.Time) ([]types.ScoredFact, error) {
	if k <= 0 {
		return nil, nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	t, ok, err := s.vecTableLocked(model)
	if err != nil || !ok {
		return nil, err
	}
	if len(q) != t.dim {
		return nil, fmt.Errorf("nearest vectors: query has %d dimensions, store has %d", len(q), t.dim)
	}
	qb := float32sToBlob(unit(q))
	lo, hi := TimeWindow{Since: since, Before: before}.msBounds()

	var query string
	var args []any
	if k <= vecMaxK {
		query = fmt.Sprintf(`SELECT fact_id, distance FROM %s WHERE embedding MATCH ? AND k = ?`, t.name)
		args = []any{qb, k}
		if !since.IsZero() {
			query += ` AND ts_ms >= ? AND wk >= ?`
			args = append(args, lo, vecWeek(lo))
		}
		if !before.IsZero() {
			query += ` AND ts_ms <= ? AND wk <= ?`
			args = append(args, hi, vecWeek(hi))
		}
		query += ` ORDER BY distance`
	} else {
		// More than a KNN query can return: score every row in the window.
		query = fmt.Sprintf(`SELECT fact_id, vec_distance_l2(embedding, ?) AS distance FROM %s WHERE ts_ms BETWEEN ? AND ? ORDER BY distance LIMIT ?`, t.name)
		args = []any{qb, lo, hi, k}
	}
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("nearest vectors: %w", err)
	}
	defer rows.Close()
	var out []types.ScoredFact
	for rows.Next() {
		var id string
		var d float64
		if err := rows.Scan(&id, &d); err != nil {
			return nil, fmt.Errorf("nearest vectors scan: %w", err)
		}
		// Unit vectors: cosine = 1 - d²/2. float32 distances leave
		// orthogonal vectors a hair above 0, so "positive" means past that.
		if sim := 1 - d*d/2; sim > 1e-6 {
			out = append(out, types.ScoredFact{FactID: types.FactID(id), Score: sim})
		}
	}
	return out, rows.Err()
}

func isNoSuchTable(err error) bool {
	return err != nil && strings.Contains(err.Error(), "no such table")
}
