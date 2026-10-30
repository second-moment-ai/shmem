// Package sqlitedrv registers the "sqlite" database/sql driver every shmem
// store opens: the SQLite C library through mattn/go-sqlite3.
//
// It keeps the DSN dialect the stores already use: each
// `_pragma=name(value)` parameter runs as `PRAGMA name(value)` on every new
// connection, in order, so per-connection settings like busy_timeout hold on
// every pooled connection. Other parameters (mode=ro, immutable=1, ...) pass
// through to SQLite's URI handling.
//
// Building it needs cgo and the sqlite_fts5 tag, which the Makefile and
// release config set; a build without the tag fails at init rather than on
// the first keyword query.
package sqlitedrv

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"net/url"
	"strings"

	sqlite3 "github.com/mattn/go-sqlite3"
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
	conn, err := d.inner.Open(base)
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
