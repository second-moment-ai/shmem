// Package accountdb is a server-wide store of accounts provisioned on
// first login: a verified email bound to a shmem account and a data
// root. It backs the OIDC verifier, which knows who a caller is but not
// where their memory lives.
//
// It stores only what shmem owns. The identity provider stays the
// source of truth for who a person is; this database records the one
// thing the provider cannot, which data root that person's memory is
// in. A root is fixed at first provision and never moves.
//
// Why SQLite and not another JSON file beside keys.json: provisioning
// writes on the request path, concurrently, and a transactional store
// avoids the flock and atomic-rename dance (and the ownership footgun
// a root-owned rename brings) that the JSON files need.
package accountdb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	_ "github.com/second-moment-ai/shmem/internal/sqlitedrv" // pure-Go driver, matches internal/store

	"github.com/second-moment-ai/shmem/serverauth"
)

// Account is one provisioned account.
type Account struct {
	// Email is the verified login email, lowercased. Primary key.
	Email string
	// User is the account identity (serverauth.Identity.User). New
	// accounts use the email; an account migrated from an older
	// identity scheme keeps its old id so its facts need no rewrite.
	User string
	Root string
	// Name is how the person is shown to others, such as "Dana Ruiz".
	// Empty when unknown, in which case surfaces show User. It is
	// display only: nothing is authorized or stored against it.
	Name      string
	CreatedAt time.Time
	LastLogin time.Time
}

// DB is a handle to the account database. It is a serverauth.Directory.
type DB struct {
	db       *sql.DB
	usersDir string
	now      func() time.Time

	// provisionMu serializes first-login provisioning, so two
	// concurrent first requests for one email create one account, and
	// two emails can never be handed the same root.
	provisionMu sync.Mutex

	hooksMu     sync.Mutex
	onProvision []func()

	// existing lists accounts provisioned elsewhere (keys.json), which
	// a first sign-in with a matching email adopts. See AdoptExisting.
	existing serverauth.Directory

	// names caches every account's name by user, rebuilt after any
	// write that can change one. Rendering asks for names per tool
	// call, so reads must not hit SQLite.
	namesMu sync.RWMutex
	names   map[string]string
}

// AdoptExisting makes a first sign-in reuse an account that another
// provider already knows. When a verified email matches an account id
// in dir (case-insensitively), the new login is bound to that id and
// its data root instead of a fresh one, so someone who had a keys.json
// key keeps their memory when they start signing in. Call before
// serving requests.
func (d *DB) AdoptExisting(dir serverauth.Directory) {
	d.existing = dir
}

var _ serverauth.Directory = (*DB)(nil)

// Open opens (creating if absent) the account database at path. New
// accounts get data roots under usersDir.
func Open(path, usersDir string) (*DB, error) {
	// Create the file 0600 before SQLite touches it: SQLite gives the
	// -wal and -shm files it creates the main file's mode, so this
	// keeps all three private from the start. restrictModes then
	// tightens any that already existed with a looser mode.
	if f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600); err != nil {
		return nil, fmt.Errorf("create account db: %w", err)
	} else {
		f.Close()
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("open account db: %w", err)
	}
	// Writes are rare (one per first login); a single connection
	// sidesteps multi-connection WAL quirks in the pure-Go driver.
	db.SetMaxOpenConns(1)
	for _, stmt := range []string{
		`PRAGMA journal_mode=WAL`,
		`PRAGMA synchronous=NORMAL`,
		// The server and an operator's `shmem-mcp accounts` can write
		// at once; wait out the other's lock instead of failing.
		`PRAGMA busy_timeout=5000`,
		`CREATE TABLE IF NOT EXISTS accounts (
			email      TEXT PRIMARY KEY,
			user       TEXT NOT NULL UNIQUE,
			root       TEXT NOT NULL UNIQUE,
			created_at INTEGER NOT NULL,
			last_login INTEGER NOT NULL,
			name       TEXT NOT NULL DEFAULT ''
		)`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			db.Close()
			return nil, fmt.Errorf("init account db: %w", err)
		}
	}
	if err := addNameColumn(db); err != nil {
		db.Close()
		return nil, err
	}
	if err := restrictModes(path); err != nil {
		db.Close()
		return nil, err
	}
	d := &DB{db: db, usersDir: usersDir, now: time.Now}
	if err := d.loadNames(); err != nil {
		db.Close()
		return nil, err
	}
	return d, nil
}

// addNameColumn migrates a database created before accounts had names.
func addNameColumn(db *sql.DB) error {
	rows, err := db.Query(`PRAGMA table_info(accounts)`)
	if err != nil {
		return fmt.Errorf("inspect account db: %w", err)
	}
	has := false
	for rows.Next() {
		var cid, notnull, pk int
		var name, typ string
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &typ, &notnull, &dflt, &pk); err != nil {
			rows.Close()
			return fmt.Errorf("inspect account db: %w", err)
		}
		if name == "name" {
			has = true
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("inspect account db: %w", err)
	}
	if has {
		return nil
	}
	if _, err := db.Exec(`ALTER TABLE accounts ADD COLUMN name TEXT NOT NULL DEFAULT ''`); err != nil {
		return fmt.Errorf("add account names: %w", err)
	}
	return nil
}

// restrictModes makes the database and its WAL and shared-memory files
// owner-only. They hold every account's email and data root.
func restrictModes(path string) error {
	for _, p := range []string{path, path + "-wal", path + "-shm"} {
		if err := os.Chmod(p, 0o600); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("restrict %s: %w", filepath.Base(p), err)
		}
	}
	return nil
}

// Close closes the database.
func (d *DB) Close() error { return d.db.Close() }

// OnProvision registers fn to run after an account is created or
// deleted (DeleteUser), so a consumer of Users (such as the server's
// cross-user resolution) sees the change immediately.
func (d *DB) OnProvision(fn func()) {
	d.hooksMu.Lock()
	d.onProvision = append(d.onProvision, fn)
	d.hooksMu.Unlock()
}

// Get returns the account for email (case-insensitive). ok is false if
// there is none.
func (d *DB) Get(email string) (Account, bool, error) {
	var a Account
	var created, last int64
	err := d.db.QueryRow(
		`SELECT email, user, root, name, created_at, last_login FROM accounts WHERE email = ?`,
		NormalizeEmail(email),
	).Scan(&a.Email, &a.User, &a.Root, &a.Name, &created, &last)
	if errors.Is(err, sql.ErrNoRows) {
		return Account{}, false, nil
	}
	if err != nil {
		return Account{}, false, fmt.Errorf("get account: %w", err)
	}
	a.CreatedAt = time.Unix(created, 0)
	a.LastLogin = time.Unix(last, 0)
	return a, true, nil
}

// Bind records an account for email with an explicit user and root,
// for migrating an existing account to email login: bind the email to
// the account's current id and root before its owner first logs in.
// It fails if the email, user, or root is already taken.
func (d *DB) Bind(email, user, root string) (Account, error) {
	email = NormalizeEmail(email)
	if email == "" || user == "" || root == "" {
		return Account{}, fmt.Errorf("bind: email, user and root are all required")
	}
	d.provisionMu.Lock()
	defer d.provisionMu.Unlock()
	if err := d.insert(email, user, root); err != nil {
		return Account{}, err
	}
	d.runHooks()
	a, _, err := d.Get(email)
	return a, err
}

// Resolve returns the identity for a verified email, provisioning a new
// account on first sight: user = the email, root = a fresh directory
// under usersDir. A returning account keeps its user and root; only its
// last-login time moves.
func (d *DB) Resolve(_ context.Context, email string) (serverauth.Identity, error) {
	email = NormalizeEmail(email)
	if email == "" {
		return serverauth.Identity{}, fmt.Errorf("%w: resolve: empty email", serverauth.ErrInvalidToken)
	}
	if a, ok, err := d.Get(email); err != nil {
		return serverauth.Identity{}, err
	} else if ok {
		if d.now().Sub(a.LastLogin) > touchInterval {
			d.touch(email)
		}
		return serverauth.Identity{User: a.User, Root: a.Root}, nil
	}

	d.provisionMu.Lock()
	defer d.provisionMu.Unlock()
	// Re-check under the lock: a concurrent first request may have won.
	if a, ok, err := d.Get(email); err != nil {
		return serverauth.Identity{}, err
	} else if ok {
		return serverauth.Identity{User: a.User, Root: a.Root}, nil
	}

	if user, root, ok, err := d.adoptable(email); err != nil {
		return serverauth.Identity{}, err
	} else if ok {
		if err := d.insert(email, user, root); err != nil {
			return serverauth.Identity{}, err
		}
		log.Printf("auth: bound %s to existing account %s → %s", email, user, root)
		d.runHooks()
		return serverauth.Identity{User: user, Root: root}, nil
	}

	root, err := d.claimRoot(email)
	if err != nil {
		return serverauth.Identity{}, err
	}
	if err := d.insert(email, email, root); err != nil {
		// Leave the claimed directory: it is empty, and removing it
		// could race a retry that just claimed it again.
		return serverauth.Identity{}, err
	}
	log.Printf("auth: provisioned account %s → %s", email, root)
	d.runHooks()
	return serverauth.Identity{User: email, Root: root}, nil
}

// errAdoptConflict refuses a first sign-in that matches an existing
// account it can't cleanly adopt. Provisioning a new account instead
// would reuse that account's id with a different root, merging two
// people's identities. It is a refusal, not an outage: retrying won't
// clear it, only an operator binding the account.
var errAdoptConflict = fmt.Errorf("%w: an existing account matches but can't be adopted automatically; bind it explicitly with accountdb.Bind", serverauth.ErrInvalidToken)

// adoptable finds the account in the existing directory whose id is
// this email. ok is false when none matches; an error means one or more
// match but none can be adopted: ids differing only in case, or an
// account already bound here.
func (d *DB) adoptable(email string) (user, root string, ok bool, err error) {
	if d.existing == nil {
		return "", "", false, nil
	}
	matches := 0
	for u, r := range d.existing.Users() {
		if NormalizeEmail(u) == email {
			matches++
			user, root = u, r
		}
	}
	switch matches {
	case 0:
		return "", "", false, nil
	case 1:
	default:
		return "", "", false, fmt.Errorf("first sign-in for %s: %d ids differ only in case: %w", email, matches, errAdoptConflict)
	}
	var taken int
	if err := d.db.QueryRow(`SELECT COUNT(*) FROM accounts WHERE user = ? OR root = ?`, user, root).Scan(&taken); err != nil {
		return "", "", false, fmt.Errorf("check existing account: %w", err)
	}
	if taken > 0 {
		return "", "", false, fmt.Errorf("first sign-in for %s: its account is already bound to another login: %w", email, errAdoptConflict)
	}
	return user, root, true, nil
}

// All lists every account, ordered by email.
func (d *DB) All() ([]Account, error) {
	rows, err := d.db.Query(`SELECT email, user, root, name, created_at, last_login FROM accounts ORDER BY email`)
	if err != nil {
		return nil, fmt.Errorf("list accounts: %w", err)
	}
	defer rows.Close()
	var out []Account
	for rows.Next() {
		var a Account
		var created, last int64
		if err := rows.Scan(&a.Email, &a.User, &a.Root, &a.Name, &created, &last); err != nil {
			return nil, fmt.Errorf("list accounts: %w", err)
		}
		a.CreatedAt, a.LastLogin = time.Unix(created, 0), time.Unix(last, 0)
		out = append(out, a)
	}
	return out, rows.Err()
}

// Users implements serverauth.Directory.
func (d *DB) Users() map[string]string {
	out := make(map[string]string)
	rows, err := d.db.Query(`SELECT user, root FROM accounts`)
	if err != nil {
		log.Printf("auth: list accounts: %v", err)
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var user, root string
		if err := rows.Scan(&user, &root); err != nil {
			log.Printf("auth: scan account: %v", err)
			return out
		}
		out[user] = root
	}
	if err := rows.Err(); err != nil {
		log.Printf("auth: list accounts: %v", err)
	}
	return out
}

// MaxNameLen bounds a display name, in characters.
const MaxNameLen = 100

// NormalizeName is the form names are stored in: control and format
// characters dropped (a name is printed into agent context and
// terminals), whitespace runs collapsed to one space, trimmed, and cut
// to MaxNameLen characters.
func NormalizeName(name string) string {
	var b strings.Builder
	space := false
	for _, r := range name {
		switch {
		case unicode.IsSpace(r):
			space = true
			continue
		case unicode.IsControl(r), unicode.Is(unicode.Cf, r), r == utf8.RuneError:
			continue
		}
		if space && b.Len() > 0 {
			b.WriteByte(' ')
		}
		space = false
		b.WriteRune(r)
	}
	out := []rune(b.String())
	if len(out) > MaxNameLen {
		out = []rune(strings.TrimSpace(string(out[:MaxNameLen])))
	}
	return string(out)
}

// SetName sets the display name of the account whose user is user, after
// NormalizeName. An empty name clears it. Setting the name it already has
// writes nothing, so callers can set it on every sign-in.
func (d *DB) SetName(user, name string) error {
	name = NormalizeName(name)
	if d.Name(user) == name {
		if _, ok := d.knownUser(user); ok {
			return nil
		}
	}
	res, err := d.db.Exec(`UPDATE accounts SET name = ? WHERE user = ?`, name, user)
	if err != nil {
		return fmt.Errorf("set name for %s: %w", user, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("set name: no account %s", user)
	}
	return d.loadNames()
}

// knownUser reports whether user has an entry in the name cache, which
// holds every account, named or not.
func (d *DB) knownUser(user string) (string, bool) {
	d.namesMu.RLock()
	defer d.namesMu.RUnlock()
	n, ok := d.names[user]
	return n, ok
}

// Name returns the display name of user, or "" when the account has none
// or isn't in this database.
func (d *DB) Name(user string) string {
	n, _ := d.knownUser(user)
	return n
}

// loadNames rebuilds the name cache from the database.
func (d *DB) loadNames() error {
	rows, err := d.db.Query(`SELECT user, name FROM accounts`)
	if err != nil {
		return fmt.Errorf("load account names: %w", err)
	}
	defer rows.Close()
	names := make(map[string]string)
	for rows.Next() {
		var user, name string
		if err := rows.Scan(&user, &name); err != nil {
			return fmt.Errorf("load account names: %w", err)
		}
		names[user] = name
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("load account names: %w", err)
	}
	d.namesMu.Lock()
	d.names = names
	d.namesMu.Unlock()
	return nil
}

// Count returns the number of accounts.
func (d *DB) Count() (int, error) {
	var n int
	err := d.db.QueryRow(`SELECT COUNT(*) FROM accounts`).Scan(&n)
	return n, err
}

func (d *DB) insert(email, user, root string) error {
	ts := d.now().Unix()
	_, err := d.db.Exec(
		`INSERT INTO accounts (email, user, root, created_at, last_login) VALUES (?, ?, ?, ?, ?)`,
		email, user, root, ts, ts)
	if err != nil {
		return fmt.Errorf("insert account %s: %w", email, err)
	}
	d.namesMu.Lock()
	if d.names == nil {
		d.names = make(map[string]string)
	}
	d.names[user] = ""
	d.namesMu.Unlock()
	return nil
}

// touchInterval bounds how often a returning account's last_login is
// rewritten. Resolve runs on every request; without the bound, every
// tool call would be a database write.
const touchInterval = time.Hour

// touch bumps last_login. Recency is advisory, so a failure is logged,
// not returned.
func (d *DB) touch(email string) {
	if _, err := d.db.Exec(`UPDATE accounts SET last_login = ? WHERE email = ?`, d.now().Unix(), email); err != nil {
		log.Printf("auth: last-login update for %s: %v", email, err)
	}
}

func (d *DB) runHooks() {
	d.hooksMu.Lock()
	hooks := d.onProvision
	d.hooksMu.Unlock()
	for _, fn := range hooks {
		fn()
	}
}

// maxSlugSuffix bounds the search for a free root. Reaching it means
// something is wrong (a directory full of stray roots), not bad luck.
const maxSlugSuffix = 1000

// claimRoot picks and creates a data root for a new account. The slug
// is readable but lossy (a.b@x.com and a-b@x.com both slug to
// "a-b-x-com"), so it is only a starting point: a candidate already
// held by another account, or already present on disk (an account
// provisioned some other way, such as keys.json), is skipped for the
// next numbered one. os.Mkdir, not MkdirAll, is the claim, so an
// existing directory is never adopted.
func (d *DB) claimRoot(email string) (string, error) {
	if err := os.MkdirAll(d.usersDir, 0o700); err != nil {
		return "", fmt.Errorf("create users dir: %w", err)
	}
	base := slugForEmail(email)
	for i := 1; i <= maxSlugSuffix; i++ {
		name := base
		if i > 1 {
			name = base + "-" + strconv.Itoa(i)
		}
		root := filepath.Join(d.usersDir, name)
		var taken int
		if err := d.db.QueryRow(`SELECT COUNT(*) FROM accounts WHERE root = ?`, root).Scan(&taken); err != nil {
			return "", fmt.Errorf("check root: %w", err)
		}
		if taken > 0 {
			continue
		}
		err := os.Mkdir(root, 0o700)
		if err == nil {
			return root, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return "", fmt.Errorf("create root %s: %w", root, err)
		}
	}
	return "", fmt.Errorf("no free data root for %s after %d candidates", email, maxSlugSuffix)
}

// slugRe matches runs of anything but lowercase alphanumerics, so a
// slug can never contain a path separator or "..".
var slugRe = regexp.MustCompile(`[^a-z0-9]+`)

// slugForEmail derives a filesystem-safe directory name from an email,
// e.g. alice@example.com → "alice-example-com".
func slugForEmail(email string) string {
	s := strings.Trim(slugRe.ReplaceAllString(strings.ToLower(email), "-"), "-")
	if s == "" {
		s = "user"
	}
	return s
}

// NormalizeEmail is the form emails are stored and matched in: trimmed
// and lowercased. The local part is technically case-sensitive, but no
// real provider issues case-varying addresses, and folding avoids two
// accounts for one person.
//
// Folding is ASCII-only: Unicode case mapping folds some distinct
// characters together (the Kelvin sign to "k"), which would let one
// address claim another's account.
func NormalizeEmail(email string) string {
	b := []byte(strings.TrimSpace(email))
	for i, c := range b {
		if 'A' <= c && c <= 'Z' {
			b[i] = c + ('a' - 'A')
		}
	}
	return string(b)
}
