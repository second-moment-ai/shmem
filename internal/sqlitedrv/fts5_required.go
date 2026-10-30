//go:build !sqlite_fts5

package sqlitedrv

// Keyword search needs FTS5, which mattn/go-sqlite3 compiles in only under
// this tag. Fail at startup instead of on the first keyword query.
func init() {
	panic("shmem must be built with -tags sqlite_fts5 (see Makefile)")
}
