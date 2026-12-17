package store

import (
	"context"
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
// A model's first use takes over its rows from the older `embeddings`
// table, in batches that each commit, so other processes writing to the
// store wait at most one batch. vec_models marks the table ready once
// every batch is in; until then it is invisible to searches and to
// MissingVectorIDs, and a process that finds it unready finishes the
// takeover itself (which also resumes one that was interrupted). The old
// rows are then deleted in the background (vec_models.legacy until done),
// resumed by whichever process next opens the table.
//
// A store opened read-only that has no vec table for a model gets one in
// the connection's temp schema instead, filled from the store's older
// `embeddings` rows. Searches are the same SQL either way.

// vecWeekMs is the width of one vec0 partition.
const vecWeekMs = int64(7 * 24 * time.Hour / time.Millisecond)

// vecAdoptBatch is how many facts one adoption transaction covers: at the
// measured ~0.1 ms per vector, well inside other processes' 5 s busy_timeout.
var vecAdoptBatch = 5000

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
	name   string // schema-qualified, e.g. main.vec_1 or temp.vec_ro_1
	id     int64  // its vec_models id (0 for a temp table)
	dim    int
	legacy bool // the model's pre-vec0 rows may not all be deleted yet
}

func migrateVecModels(db *sql.DB) error {
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS vec_models (
		id    INTEGER PRIMARY KEY AUTOINCREMENT, -- never reused, nor vec_<id>
		model TEXT NOT NULL UNIQUE,
		dim   INTEGER NOT NULL,
		ready INTEGER NOT NULL DEFAULT 0,
		legacy INTEGER NOT NULL DEFAULT 1
	)`); err != nil {
		return fmt.Errorf("migrate vec_models: %w", err)
	}
	return nil
}

// vecTableLocked returns model's vec table, or ok=false when there is none
// yet or it is still taking over older vectors. Caller holds s.mu.
func (s *FactStore) vecTableLocked(model string) (vecTable, bool, error) {
	s.vecMu.Lock()
	t, ok := s.vecTables[model]
	s.vecMu.Unlock()
	if ok {
		return t, true, nil
	}
	var id int64
	var dim int
	var legacy bool
	err := s.db.QueryRow(`SELECT id, dim, legacy FROM vec_models WHERE model = ? AND ready`, model).Scan(&id, &dim, &legacy)
	if err == nil {
		t := vecTable{name: fmt.Sprintf("main.vec_%d", id), id: id, dim: dim, legacy: legacy}
		s.cacheVecTable(model, t)
		return t, true, nil
	}
	if !errors.Is(err, sql.ErrNoRows) && !isNoSuchTable(err) {
		return vecTable{}, false, fmt.Errorf("vec table for %s: %w", model, err)
	}
	return vecTable{}, false, nil
}

// ensureVecTable returns model's vec table, creating it for dim if it does
// not exist, and taking over the model's rows from the older `embeddings`
// table if that hasn't finished. It takes s.mu itself, a batch at a time,
// so a long takeover doesn't hold up this process's other reads and writes.
func (s *FactStore) ensureVecTable(model string, dim int) (vecTable, error) {
	s.mu.Lock()
	t, ok, err := s.vecTableLocked(model)
	if err == nil && !ok {
		if s.readOnly {
			t, err = s.tempVecTableLocked(model, dim)
			ok = err == nil
		} else {
			t, err = s.claimVecTableLocked(model, dim)
		}
	}
	s.mu.Unlock()
	if err != nil {
		return t, err
	}
	if !ok {
		if err := s.adoptEmbeddings(t, model); err != nil {
			return vecTable{}, err
		}
		// By id: another process may have replaced the table meanwhile
		// (a different dimension), and its table isn't finished.
		s.mu.Lock()
		res, err := s.db.Exec(`UPDATE vec_models SET ready = 1 WHERE id = ?`, t.id)
		s.mu.Unlock()
		if err != nil {
			return vecTable{}, fmt.Errorf("create vec table: %w", err)
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return vecTable{}, fmt.Errorf("create vec table: %s was replaced while it was filled", t.name)
		}
		t.legacy = true
		s.cacheVecTable(model, t)
	}
	if t.legacy && !s.readOnly {
		s.clearLegacyAsync(model, t)
	}
	return t, nil
}

// clearLegacyAsync deletes model's pre-vec0 rows in the background, unless
// that is already under way. Close stops it after the current chunk; the
// next process to open the table picks it up again.
func (s *FactStore) clearLegacyAsync(model string, t vecTable) {
	s.vecMu.Lock()
	defer s.vecMu.Unlock()
	if s.clearing[model] {
		return
	}
	if s.closing == nil {
		s.closing = make(chan struct{})
	}
	select {
	case <-s.closing:
		return
	default:
	}
	if s.clearing == nil {
		s.clearing = map[string]bool{}
	}
	s.clearing[model] = true
	s.bg.Add(1)
	go func() {
		defer s.bg.Done()
		err := s.clearLegacy(model, t, s.closing)
		s.vecMu.Lock()
		delete(s.clearing, model)
		if c, ok := s.vecTables[model]; ok && err == nil && c.id == t.id {
			c.legacy = false
			s.vecTables[model] = c
		}
		s.vecMu.Unlock()
	}()
}

// claimVecTableLocked returns model's unready vec table for dim, creating
// it (with its delete trigger) if there is none. One left at another
// dimension by an interrupted takeover is dropped first. Caller holds s.mu.
//
// It reads vec_models before it writes, so it takes the write lock first
// (see withImmediateTx): a deferred transaction would hold a read snapshot
// and fail at once, rather than wait, while another process writes.
func (s *FactStore) claimVecTableLocked(model string, dim int) (vecTable, error) {
	var t vecTable
	err := withImmediateTx(s.db, func(c *sql.Conn) error {
		ctx := context.Background()
		var id int64
		var have int
		err := c.QueryRowContext(ctx, `SELECT id, dim FROM vec_models WHERE model = ?`, model).Scan(&id, &have)
		if err == nil && have == dim {
			t = vecTable{name: fmt.Sprintf("main.vec_%d", id), id: id, dim: dim}
			return nil
		}
		if err == nil {
			if err := dropVecTableOn(c, model, fmt.Sprintf("vec_%d", id)); err != nil {
				return err
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		res, err := c.ExecContext(ctx, `INSERT INTO vec_models (model, dim) VALUES (?, ?)`, model, dim)
		if err != nil {
			return err
		}
		newID, _ := res.LastInsertId()
		name := fmt.Sprintf("vec_%d", newID)
		if _, err := c.ExecContext(ctx, vecTableDDL("main."+name, dim)); err != nil {
			return err
		}
		if _, err := c.ExecContext(ctx, fmt.Sprintf(`CREATE TRIGGER IF NOT EXISTS %s_fact_ad AFTER DELETE ON facts BEGIN
		DELETE FROM %s WHERE rid = old.rowid;
	END`, name, name)); err != nil {
			return fmt.Errorf("trigger: %w", err)
		}
		t = vecTable{name: "main." + name, id: newID, dim: dim}
		return nil
	})
	if err != nil {
		return vecTable{}, fmt.Errorf("create vec table: %w", err)
	}
	return t, nil
}

// dropVecTableOn drops a main-schema vec table (bare name, e.g. vec_1),
// its trigger and its vec_models row, inside c's transaction.
func dropVecTableOn(c *sql.Conn, model, bare string) error {
	ctx := context.Background()
	for _, stmt := range []string{
		`DROP TRIGGER IF EXISTS ` + bare + `_fact_ad`,
		`DROP TABLE IF EXISTS main.` + bare,
	} {
		if _, err := c.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("drop vec table: %w", err)
		}
	}
	if _, err := c.ExecContext(ctx, `DELETE FROM vec_models WHERE model = ?`, model); err != nil {
		return fmt.Errorf("drop vec table: %w", err)
	}
	return nil
}

// tempVecTableLocked is ensureVecTable for a store this process can't
// write: the table lives in the temp schema for this connection's life.
// Caller holds s.mu for writing.
func (s *FactStore) tempVecTableLocked(model string, dim int) (vecTable, error) {
	s.tempVecSeq++
	t := vecTable{name: fmt.Sprintf("temp.vec_ro_%d", s.tempVecSeq), dim: dim}
	if _, err := s.db.Exec(vecTableDDL(t.name, dim)); err != nil {
		return vecTable{}, fmt.Errorf("create temp vec table: %w", err)
	}
	if err := s.adoptEmbeddingsLocked(t, model); err != nil {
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

// adoptEmbeddings copies model's vectors of the right size and nonzero
// length from the pre-vec0 `embeddings` table into the main-schema table t.
// Vectors it can't use are left for clearLegacy with the rest; their facts
// read as missing and are embedded again.
//
// It walks fact_times in timestamp order, vecAdoptBatch facts per
// transaction, each an INSERT ... SELECT normalizing with sqlite-vec's
// vec_normalize. Time order matters: it fills each partition's chunks in
// turn, where fact-id order (effectively random weeks) took 223 s on a
// 600k-vector store. Rows t already holds are skipped, so a takeover two
// processes run at once, or one resumed after an interruption, inserts
// each vector once.
//
// The write lock is held only to insert vectors already read, and the old
// rows are deleted only once every batch is in (see clearLegacy). Measured on a 600k-vector
// store on network storage, an INSERT ... SELECT held the lock through
// seconds of cold random reads per batch, and deleting each batch's old
// rows let the next batch reuse the scattered pages they freed (4.4 s a
// batch, 9 minutes in all).
func (s *FactStore) adoptEmbeddings(t vecTable, model string) error {
	if ok, err := s.hasLegacyEmbeddings(); err != nil || !ok {
		return err
	}
	if s.noFactTimes {
		return fmt.Errorf("adopt embeddings: store has no fact_times")
	}
	sel := fmt.Sprintf(`SELECT b.rid, %[1]s, vec_normalize(e.vec), b.ts_ms, f.id
		FROM (SELECT rid, ts_ms FROM fact_times
			WHERE (ts_ms, rid) > (?, ?) AND (ts_ms, rid) <= (?, ?) ORDER BY ts_ms, rid) b
		JOIN facts f ON f.rowid = b.rid
		JOIN embeddings e ON e.fact_id = f.id AND e.model = ?
		WHERE length(e.vec) = ? AND vec_distance_l2(e.vec, ?) > 0
		AND NOT EXISTS (SELECT 1 FROM %[2]s_rowids r WHERE r.rowid = b.rid)`,
		sqlVecWeek("b.ts_ms"), t.name)
	zero := make([]byte, 4*t.dim)
	type row struct {
		rid, wk int64
		vec     []byte
		ms      int64
		id      string
	}
	loTs, loRid := int64(math.MinInt64), int64(math.MinInt64)
	for done := false; !done; {
		hiTs, hiRid := int64(math.MaxInt64), int64(math.MaxInt64)
		err := s.db.QueryRow(`SELECT ts_ms, rid FROM fact_times WHERE (ts_ms, rid) > (?, ?)
			ORDER BY ts_ms, rid LIMIT 1 OFFSET ?`, loTs, loRid, vecAdoptBatch-1).Scan(&hiTs, &hiRid)
		if errors.Is(err, sql.ErrNoRows) {
			done = true
		} else if err != nil {
			return fmt.Errorf("adopt embeddings: %w", err)
		}
		// Read the batch first, holding no lock: on a cold cache its rows
		// are random reads, seconds of them. Only the inserts need the
		// write lock.
		rows, err := s.db.Query(sel, loTs, loRid, hiTs, hiRid, model, 4*t.dim, zero)
		if err != nil {
			return fmt.Errorf("adopt embeddings: %w", err)
		}
		var got []row
		for rows.Next() {
			var r row
			if err := rows.Scan(&r.rid, &r.wk, &r.vec, &r.ms, &r.id); err != nil {
				rows.Close()
				return fmt.Errorf("adopt embeddings scan: %w", err)
			}
			got = append(got, r)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return fmt.Errorf("adopt embeddings: %w", err)
		}
		vecAdoptReadHook()
		if err := s.inTx(func(c *sql.Conn) error {
			ctx := context.Background()
			ins, err := c.PrepareContext(ctx, vecInsertSQL(t))
			if err != nil {
				return err
			}
			defer ins.Close()
			for _, r := range got {
				if _, err := ins.ExecContext(ctx, r.rid, r.wk, r.vec, r.ms, r.id); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return fmt.Errorf("adopt embeddings: %w", err)
		}
		if err := vecAdoptHook(); err != nil {
			return err
		}
		loTs, loRid = hiTs, hiRid
	}
	return nil
}

// clearLegacy deletes model's rows from the pre-vec0 `embeddings` table,
// in rowid order (the table's own order on disk), each range read before
// the write lock is taken to delete it, then clears vec_models.legacy. It
// returns errClosing early if stop closes. On a 600k-vector store it takes
// about two minutes, which is why it runs after the table is ready.
func (s *FactStore) clearLegacy(model string, t vecTable, stop <-chan struct{}) error {
	if ok, err := s.hasLegacyEmbeddings(); err != nil {
		return err
	} else if ok {
		after := int64(math.MinInt64)
		for {
			select {
			case <-stop:
				return errClosing
			default:
			}
			var last sql.NullInt64
			if err := s.db.QueryRow(`SELECT max(rowid) FROM (SELECT rowid FROM embeddings
				WHERE rowid > ? ORDER BY rowid LIMIT ?)`, after, vecClearBatch).Scan(&last); err != nil {
				return fmt.Errorf("clear old vectors: %w", err)
			}
			if !last.Valid {
				break
			}
			if err := s.inTx(func(c *sql.Conn) error {
				_, err := c.ExecContext(context.Background(), `DELETE FROM embeddings WHERE rowid > ? AND rowid <= ? AND model = ?`, after, last.Int64, model)
				return err
			}); err != nil {
				return fmt.Errorf("clear old vectors: %w", err)
			}
			after = last.Int64
		}
	}
	return s.inTx(func(c *sql.Conn) error {
		_, err := c.ExecContext(context.Background(), `UPDATE vec_models SET legacy = 0 WHERE id = ?`, t.id)
		return err
	})
}

var errClosing = errors.New("store closing")

// vecAdoptHook runs after each adoption batch commits, and
// vecAdoptReadHook between a batch's read and its insert; tests use them.
var (
	vecAdoptHook     = func() error { return nil }
	vecAdoptReadHook = func() {}
)

// vecClearBatch is how many old rows clearLegacy deletes per transaction.
// Small, since closing the store (which db.Cache does on every write)
// waits for the current one.
var vecClearBatch = 1000

// inTx runs fn in a write transaction under s.mu, taking the write lock
// first (see withImmediateTx).
func (s *FactStore) inTx(fn func(*sql.Conn) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return withImmediateTx(s.db, fn)
}

// sqlVecWeek is vecWeek as an SQL expression over ms.
func sqlVecWeek(ms string) string {
	return fmt.Sprintf(`CASE WHEN %[1]s >= 0 THEN %[1]s / %[2]d ELSE -((-%[1]s + %[2]d - 1) / %[2]d) END`, ms, vecWeekMs)
}

func (s *FactStore) hasLegacyEmbeddings() (bool, error) {
	var n int
	err := s.db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = 'embeddings'`).Scan(&n)
	return n > 0, err
}

// adoptEmbeddingsLocked fills a read-only store's temp table t from the
// `embeddings` table, through Go, in time order (see adoptEmbeddings).
// Caller holds s.mu.
func (s *FactStore) adoptEmbeddingsLocked(t vecTable, model string) error {
	if ok, err := s.hasLegacyEmbeddings(); err != nil || !ok {
		return err
	}
	rows, err := s.db.Query(`SELECT f.rowid, f.id, f.timestamp, e.vec FROM embeddings e JOIN facts f ON f.id = e.fact_id WHERE e.model = ? AND length(e.vec) = ?`, model, 4*t.dim)
	if err != nil {
		return fmt.Errorf("adopt embeddings: %w", err)
	}
	type row struct {
		rid int64
		id  string
		ms  int64
		vec []float32
	}
	var ordered []row
	for rows.Next() {
		var r row
		var ts string
		var blob []byte
		if err := rows.Scan(&r.rid, &r.id, &ts, &blob); err != nil {
			rows.Close()
			return fmt.Errorf("adopt embeddings scan: %w", err)
		}
		tm, err := parseTimestamp(ts)
		if err != nil {
			continue
		}
		if r.vec = unit(blobToFloat32s(blob)); r.vec != nil {
			r.ms = timeMs(tm)
			ordered = append(ordered, r)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("adopt embeddings: %w", err)
	}
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].ms < ordered[j].ms })
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	ins, err := tx.Prepare(vecInsertSQL(t))
	if err != nil {
		return fmt.Errorf("adopt embeddings: prepare: %w", err)
	}
	defer ins.Close()
	for _, r := range ordered {
		if _, err := ins.Exec(r.rid, vecWeek(r.ms), float32sToBlob(r.vec), r.ms, r.id); err != nil {
			return fmt.Errorf("adopt embeddings: insert: %w", err)
		}
	}
	return tx.Commit()
}

// vecInsertSQL inserts (rid, wk, embedding, ts_ms, fact_id) into t, only if
// that fact is still there and t has no vector for it. Run under the write
// lock, it covers a fact deleted, or a vector saved, by someone else since
// the caller read it: the delete trigger can't remove a vector that isn't
// in yet, and a stale one would pass to whatever fact reuses the rowid.
func vecInsertSQL(t vecTable) string {
	return fmt.Sprintf(`INSERT INTO %[1]s (rid, wk, embedding, ts_ms, fact_id)
		SELECT ?1, ?2, ?3, ?4, ?5
		WHERE EXISTS (SELECT 1 FROM main.facts WHERE rowid = ?1 AND id = ?5)
		AND NOT EXISTS (SELECT 1 FROM %[1]s_rowids WHERE rowid = ?1)`, t.name)
}

// timeMs is a fact timestamp in the milliseconds fact_times uses (SQLite
// rounds to the nearest millisecond).
func timeMs(t time.Time) int64 {
	return int64(math.Round(float64(t.UnixNano()) / 1e6))
}

// unit returns v scaled to length 1, or nil if v is all zeros: such a
// vector has no direction, and stored or queried at length 0 it would sit
// at the same distance from every unit vector, a cosine of 0.5.
func unit(v []float32) []float32 {
	var n float64
	for _, x := range v {
		n += float64(x) * float64(x)
	}
	if n == 0 || math.IsNaN(n) || math.IsInf(n, 0) {
		return nil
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
	_, err := s.ensureVecTable(model, dim)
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
	return withImmediateTx(s.db, func(c *sql.Conn) error {
		if err := dropVecTableOn(c, model, strings.TrimPrefix(t.name, "main.")); err != nil {
			return fmt.Errorf("reset vectors: %w", err)
		}
		return nil
	})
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
// Facts that no longer exist are skipped, and so are all-zero vectors (see
// unit), whose facts stay missing.
func (s *FactStore) SaveVectors(model string, vecs map[types.FactID][]float32) error {
	if len(vecs) == 0 {
		return nil
	}
	dim := 0
	for _, v := range vecs {
		dim = len(v)
		break
	}
	if _, err := s.ensureVecTable(model, dim); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok, err := s.vecTableLocked(model)
	if err != nil {
		return err
	}
	if !ok { // reset meanwhile
		return fmt.Errorf("save vectors: no vec table for %s", model)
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
	// In time order, so each partition's chunks fill in turn (see
	// adoptEmbeddings).
	ids = ids[:0]
	for id := range vecs {
		if _, ok := where[id]; ok {
			ids = append(ids, id)
		}
	}
	sort.Slice(ids, func(i, j int) bool { return where[ids[i]].ms < where[ids[j]].ms })
	err = withImmediateTx(s.db, func(c *sql.Conn) error {
		ctx := context.Background()
		del, err := c.PrepareContext(ctx, fmt.Sprintf(`DELETE FROM %s WHERE rid = ?`, t.name))
		if err != nil {
			return fmt.Errorf("prepare: %w", err)
		}
		defer del.Close()
		ins, err := c.PrepareContext(ctx, vecInsertSQL(t))
		if err != nil {
			return fmt.Errorf("prepare: %w", err)
		}
		defer ins.Close()
		for _, id := range ids {
			rt := where[id]
			if _, err := del.ExecContext(ctx, rt.rid); err != nil {
				return err
			}
			v := unit(vecs[id])
			if v == nil {
				continue
			}
			if _, err := ins.ExecContext(ctx, rt.rid, vecWeek(rt.ms), float32sToBlob(v), rt.ms, string(id)); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("save vectors: %w", err)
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

// NearestVectors returns up to k facts whose stored vector for model is
// nearest q, best first, scored by cosine similarity. A zero bound in
// since/before is open; the bounds are applied at millisecond resolution,
// a millisecond wide (callers needing the exact window recheck). Facts
// with no positive similarity are left out.
//
// A non-empty meta restricts the search to facts whose metadata matches it,
// and a non-empty exclude leaves out the facts it matches (see
// TimeWindow.Exclude); both apply before the k cut. sqlite-vec's KNN query
// can only constrain its own columns, so a metadata filter always takes
// the scan form, which scores just the matching rows. An exclusion keeps
// the KNN form: it asks for more neighbours, doubling k up to vecMaxK,
// until k of them are not excluded, and only then falls back to the scan.
func (s *FactStore) NearestVectors(model string, q []float32, k int, since, before time.Time, meta, exclude types.MetaFilter) ([]types.ScoredFact, error) {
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
	qu := unit(q)
	if qu == nil {
		return nil, nil
	}
	qb := float32sToBlob(qu)
	lo, hi := TimeWindow{Since: since, Before: before}.msBounds()

	if k <= vecMaxK && meta.IsZero() {
		for kk := k; ; kk = min(kk*2, vecMaxK) {
			excluded := "0"
			var args []any
			if !exclude.IsZero() {
				cond, a := exclude.SQL("metadata")
				excluded = "rid IN (SELECT rowid FROM facts WHERE " + cond + ")"
				args = append(args, a...)
			}
			query := `SELECT fact_id, distance, ` + excluded + ` FROM ` + t.name + ` WHERE embedding MATCH ? AND k = ?`
			args = append(args, qb, kk)
			if !since.IsZero() {
				query += ` AND ts_ms >= ? AND wk >= ?`
				args = append(args, lo, vecWeek(lo))
			}
			if !before.IsZero() {
				query += ` AND ts_ms <= ? AND wk <= ?`
				args = append(args, hi, vecWeek(hi))
			}
			query += ` ORDER BY distance`
			out, done, err := s.scanNearest(query, args, kk, k)
			if err != nil || done || exclude.IsZero() {
				return out, err
			}
			if kk == vecMaxK {
				break // vecMaxK neighbours were not enough: scan
			}
		}
	}
	// More than a KNN query can return, a metadata filter, or an exclusion
	// the widest KNN could not get past: score every row in the window
	// that passes the filters.
	where := `ts_ms BETWEEN ? AND ?`
	args := []any{qb, lo, hi}
	if cond, metaArgs := (TimeWindow{Meta: meta, Exclude: exclude}).metaRowFilter("rid"); cond != "" {
		where += ` AND ` + cond
		args = append(args, metaArgs...)
	}
	query := fmt.Sprintf(`SELECT fact_id, vec_distance_l2(embedding, ?) AS distance, 0 FROM %s WHERE %s ORDER BY distance LIMIT ?`, t.name, where)
	args = append(args, k)
	out, _, err := s.scanNearest(query, args, k, k)
	return out, err
}

// scanNearest runs a NearestVectors query, whose rows are (fact_id,
// distance, excluded) ordered by distance, at most asked of them. It keeps
// up to want rows that are not excluded and have positive similarity.
// done reports that the rows say all there is: want were kept, or the
// query ran out of rows (fewer than asked) or of positive similarity.
func (s *FactStore) scanNearest(query string, args []any, asked, want int) (out []types.ScoredFact, done bool, err error) {
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, false, fmt.Errorf("nearest vectors: %w", err)
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		n++
		var id string
		var d sql.NullFloat64 // NULL if a stored vector holds a NaN
		var excluded bool
		if err := rows.Scan(&id, &d, &excluded); err != nil {
			return nil, false, fmt.Errorf("nearest vectors scan: %w", err)
		}
		// Unit vectors: cosine = 1 - d²/2. float32 distances leave
		// orthogonal vectors a hair above 0, so "positive" means past that.
		sim := 1 - d.Float64*d.Float64/2
		if d.Valid && sim <= 1e-6 {
			done = true // ordered by distance: no positive similarity follows
			continue
		}
		if d.Valid && !excluded && len(out) < want {
			out = append(out, types.ScoredFact{FactID: types.FactID(id), Score: sim})
		}
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	return out, done || len(out) >= want || n < asked, nil
}

func isNoSuchTable(err error) bool {
	return err != nil && strings.Contains(err.Error(), "no such table")
}
