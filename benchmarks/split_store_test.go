package benchmarks

// TestSplitStore writes a split copy of a shmem store: every fact longer
// than the SHMEM_EXP_SPLIT_FACTS setting is replaced by its pieces
// (db.SplitFacts), as if the store had been saved with splitting on.
//
//	SPLIT_SRC   source SQLite file, opened read-only (immutable)
//	SPLIT_DST   the copy to write (must not exist)
//	SHMEM_EXP_SPLIT_FACTS  chars[:overlap]
//
// Pieces keep every column of the fact (source, time, created_at, caller,
// project, scope, owner) and its metadata, plus the split keys, and the
// fact's project memberships. The keyword index and fact time order follow
// the inserts through the store's triggers; stored embeddings of a split
// fact go with it, and the replays embed the pieces themselves.

import (
	"database/sql"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/types"
)

func TestSplitStore(t *testing.T) {
	src, dst := os.Getenv("SPLIT_SRC"), os.Getenv("SPLIT_DST")
	if src == "" || dst == "" {
		t.Skip("set SPLIT_SRC, SPLIT_DST and " + db.SplitFactsEnv)
	}
	sf, err := db.ParseSplitFacts(os.Getenv(db.SplitFactsEnv))
	if err != nil || sf == nil {
		t.Fatalf("%s: %v (must be set)", db.SplitFactsEnv, err)
	}
	if _, err := os.Stat(dst); err == nil {
		t.Fatalf("%s exists", dst)
	}
	// The copy is written under a temporary name and renamed only once
	// the split is committed, so a failed run leaves no store behind.
	tmp := dst + ".partial"
	os.Remove(tmp)
	defer os.Remove(tmp)
	in, err := sql.Open("sqlite", "file:"+src+"?immutable=1&mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := in.Exec(`VACUUM INTO ?`, tmp); err != nil {
		in.Close()
		t.Fatalf("copy: %v", err)
	}
	in.Close()

	conn, err := openRaw(tmp)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	tx, err := conn.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	type long struct {
		id, content string
		meta        sql.NullString
	}
	rows, err := tx.Query(`SELECT id, content, metadata FROM facts WHERE length(CAST(content AS BLOB)) > ? ORDER BY rowid`, sf.Chars)
	if err != nil {
		t.Fatal(err)
	}
	var todo []long
	for rows.Next() {
		var l long
		if err := rows.Scan(&l.id, &l.content, &l.meta); err != nil {
			t.Fatal(err)
		}
		todo = append(todo, l)
	}
	rows.Close()

	// Older stores lack some columns: copy whichever the store has.
	var keep []string
	hasDedup := false
	crows, err := tx.Query(`SELECT name FROM pragma_table_info('facts')`)
	if err != nil {
		t.Fatal(err)
	}
	for crows.Next() {
		var c string
		crows.Scan(&c)
		switch c {
		case "id", "content", "metadata", "remote_id":
		case "dedup_key":
			hasDedup = true
		default:
			keep = append(keep, c)
		}
	}
	crows.Close()
	cols := strings.Join(keep, ", ")
	dedupCol, dedupVal := "", ""
	if hasDedup {
		dedupCol, dedupVal = "dedup_key, ", "CASE WHEN dedup_key IS NULL THEN NULL ELSE dedup_key || ':piece:' || ? END, "
	}
	pieces, maxLen := 0, 0
	for _, l := range todo {
		md := map[string]string{}
		if l.meta.Valid && l.meta.String != "" {
			if err := json.Unmarshal([]byte(l.meta.String), &md); err != nil {
				t.Fatalf("metadata of a fact: %v", err)
			}
		}
		parts := sf.Split(types.Fact{ID: types.FactID(l.id), Content: l.content, Metadata: md})
		if len(parts) <= 1 {
			continue
		}
		for _, p := range parts {
			mj, _ := json.Marshal(p.Metadata)
			args := []any{string(p.ID), p.Content, string(mj)}
			if hasDedup {
				args = append(args, p.Metadata[db.SplitPieceKey])
			}
			args = append(args, l.id)
			if _, err := tx.Exec(`INSERT INTO facts (id, content, metadata, `+dedupCol+cols+`)
				SELECT ?, ?, ?, `+dedupVal+cols+`
				FROM facts WHERE id = ?`, args...); err != nil {
				t.Fatalf("insert piece: %v", err)
			}
			if _, err := tx.Exec(`INSERT OR IGNORE INTO memberships (fact_id, project, actor, ts)
				SELECT ?, project, actor, ts FROM memberships WHERE fact_id = ?`, string(p.ID), l.id); err != nil {
				t.Fatalf("copy memberships: %v", err)
			}
			pieces++
			maxLen = max(maxLen, len(p.Content))
		}
		if _, err := tx.Exec(`DELETE FROM memberships WHERE fact_id = ?`, l.id); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(`DELETE FROM facts WHERE id = ?`, l.id); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec("PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
		t.Fatal(err)
	}
	var n int
	conn.QueryRow(`SELECT count(*) FROM facts`).Scan(&n)
	conn.Close()
	if err := os.Rename(tmp, dst); err != nil {
		t.Fatal(err)
	}
	t.Logf("split %d facts into %d pieces (longest %d bytes); store now holds %d facts", len(todo), pieces, maxLen, n)
}
