// Package sqlitedrv registers the "sqlite" database/sql driver every shmem
// store opens: the SQLite C library through mattn/go-sqlite3, with
// sqlite-vec compiled in (see internal/sqlitevec).
//
// It keeps the DSN dialect the stores already use: each
// `_pragma=name(value)` parameter runs as `PRAGMA name(value)` on every new
// connection, in order, so per-connection settings like busy_timeout hold on
// every pooled connection. Other parameters (mode=ro, immutable=1, ...) pass
// through to SQLite's URI handling.
//
// mattn sets `synchronous = NORMAL` on every connection unless told
// otherwise; this driver tells it FULL, SQLite's own default, so a store
// that wants NORMAL says so with a `_pragma` (which runs after it).
//
// Building it needs cgo and the sqlite_fts5 tag, which the Makefile and
// release config set; a build without the tag fails at init rather than on
// the first keyword query.
package sqlitedrv

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"net/url"
	"strings"

	sqlite3 "github.com/mattn/go-sqlite3"

	// Registers sqlite-vec's vec0 with every connection.
	_ "github.com/second-moment-ai/shmem/internal/sqlitevec"
)

// DriverName is the name stores pass to sql.Open.
const DriverName = "sqlite"

func init() {
	sql.Register(DriverName, &pragmaDriver{})
}

type pragmaDriver struct {
	inner sqlite3.SQLiteDriver
}

func (d *pragmaDriver) Open(dsn string) (driver.Conn, error) {
	base, pragmas, err := splitPragmas(dsn)
	if err != nil {
		return nil, err
	}
	if err := checkTestOpen(base); err != nil {
		return nil, err
	}
	conn, err := d.inner.Open(withSync(base))
	if err != nil {
		return nil, err
	}
	c := conn.(*sqlite3.SQLiteConn)
	for _, p := range pragmas {
		if _, err := c.ExecContext(context.Background(), "PRAGMA "+p, nil); err != nil {
			c.Close()
			return nil, fmt.Errorf("sqlite: PRAGMA %s: %w", p, err)
		}
	}
	return c, nil
}

// withSync adds `_sync=FULL` to dsn unless it already sets mattn's
// synchronous parameter.
func withSync(dsn string) string {
	sep := "?"
	if i := strings.IndexByte(dsn, '?'); i >= 0 {
		for _, kv := range strings.Split(dsn[i+1:], "&") {
			if k, _, _ := strings.Cut(kv, "="); k == "_sync" || k == "_synchronous" {
				return dsn
			}
		}
		sep = "&"
	}
	return dsn + sep + "_sync=FULL"
}

// splitPragmas removes the `_pragma=` parameters from dsn and returns them
// unescaped, in order.
func splitPragmas(dsn string) (string, []string, error) {
	i := strings.IndexByte(dsn, '?')
	if i < 0 {
		return dsn, nil, nil
	}
	var keep, pragmas []string
	for _, kv := range strings.Split(dsn[i+1:], "&") {
		if kv == "" {
			continue
		}
		if v, ok := strings.CutPrefix(kv, "_pragma="); ok {
			p, err := url.QueryUnescape(v)
			if err != nil {
				return "", nil, fmt.Errorf("sqlite: bad _pragma %q: %w", v, err)
			}
			pragmas = append(pragmas, p)
			continue
		}
		keep = append(keep, kv)
	}
	base := dsn[:i]
	if len(keep) > 0 {
		base += "?" + strings.Join(keep, "&")
	}
	return base, pragmas, nil
}

// IsBusy reports whether err is SQLite's SQLITE_BUSY ("database is
// locked"), in any of its extended forms, from a statement or from opening
// a connection.
func IsBusy(err error) bool {
	var se sqlite3.Error
	return errors.As(err, &se) && se.Code == sqlite3.ErrBusy
}
