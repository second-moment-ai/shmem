package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	sqlite3 "github.com/mattn/go-sqlite3"

	"github.com/second-moment-ai/shmem/internal/types"
)

// ErrExists marks a write refused because the row is already there: a
// fact under an id or a dedup key the store holds.
var ErrExists = errors.New("already exists")

// querier is what a statement runs on: the connection pool, or the one
// connection a unit of work holds.
type querier interface {
	Exec(query string, args ...any) (sql.Result, error)
	Query(query string, args ...any) (*sql.Rows, error)
	QueryRow(query string, args ...any) *sql.Row
}

// ctxConn runs statements on one connection under a context.
type ctxConn struct {
	ctx context.Context
	c   *sql.Conn
}

func (x ctxConn) Exec(q string, args ...any) (sql.Result, error) {
	return x.c.ExecContext(x.ctx, q, args...)
}

func (x ctxConn) Query(q string, args ...any) (*sql.Rows, error) {
	return x.c.QueryContext(x.ctx, q, args...)
}

func (x ctxConn) QueryRow(q string, args ...any) *sql.Row {
	return x.c.QueryRowContext(x.ctx, q, args...)
}

// ReadTx reads the store as of one moment: every read in a View, or in
// an Update, sees the same facts and memberships, plus the Update's own
// writes.
//
// Once a call fails, the unit of work is over: every later call returns
// that error, and an Update is rolled back whatever its function
// returns. A store that cannot continue a transaction after a failed
// statement behaves the same way, so callers written against this one
// hold on that one.
type ReadTx struct {
	q   querier
	err error
}

// Tx is one unit of work on the store: what it writes is committed
// together or not at all, and no other writer changes the store while
// it runs, so it may read and then write what the read decided.
type Tx struct {
	ReadTx
	inserted int
}

// fail records the unit's first error.
func (t *ReadTx) fail(err error) error {
	if err != nil && t.err == nil {
		t.err = err
	}
	return err
}

// Update runs fn as one unit of work. Its writes commit when fn returns
// nil, and none of them do when it returns an error, a call on the Tx
// failed, or it panics.
//
// fn must do its work through the Tx alone. The store's own methods wait
// for the unit to finish, so calling one from fn never returns; and the
// unit holds the store's write lock, so fn should not wait on anything
// outside the store (a model, a network call).
func (s *FactStore) Update(ctx context.Context, fn func(*Tx) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx := &Tx{}
	if err := s.unit(ctx, "BEGIN IMMEDIATE", &tx.ReadTx, func() error { return fn(tx) }, true); err != nil {
		return err
	}
	s.indexRankingAfterWrite(tx.inserted)
	return nil
}

// View runs fn against one snapshot of the store.
func (s *FactStore) View(ctx context.Context, fn func(*ReadTx) error) error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	tx := &ReadTx{}
	return s.unit(ctx, "BEGIN", tx, func() error { return fn(tx) }, false)
}

// unit runs fn in a transaction on one connection: begun with begin,
// committed when commit is set and nothing failed, rolled back
// otherwise. BEGIN IMMEDIATE takes the write lock before the first
// statement (see withImmediateTx for why a write must).
func (s *FactStore) unit(ctx context.Context, begin string, tx *ReadTx, fn func() error, commit bool) (err error) {
	c, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer c.Close()
	if _, err := c.ExecContext(ctx, begin); err != nil {
		return fmt.Errorf("%s: %w", begin, err)
	}
	// The rollback runs under its own context: a cancelled one must not
	// leave the transaction open on a connection going back to the pool.
	rollback := func() { _, _ = c.ExecContext(context.WithoutCancel(ctx), "ROLLBACK") }
	done := false
	defer func() {
		if !done {
			rollback() // fn panicked
		}
	}()
	tx.q = ctxConn{ctx, c}
	err = fn()
	done = true
	// A function that keeps its Tx finds it closed.
	tx.q = closedTx{}
	if err == nil {
		err = tx.err
	}
	if err != nil || !commit {
		rollback()
		return err
	}
	if _, err := c.ExecContext(ctx, "COMMIT"); err != nil {
		rollback()
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

// errTxDone is what a Tx answers once its unit of work has ended.
var errTxDone = errors.New("store: the unit of work has ended")

// closedTx is the querier of a finished unit.
type closedTx struct{}

func (closedTx) Exec(string, ...any) (sql.Result, error) { return nil, errTxDone }
func (closedTx) Query(string, ...any) (*sql.Rows, error) { return nil, errTxDone }
func (closedTx) QueryRow(string, ...any) *sql.Row {
	// database/sql has no way to build a failed Row, so a finished unit
	// is refused before it gets here (see ReadTx.live).
	panic(errTxDone)
}

// live reports the error that stops the unit from running a statement.
func (t *ReadTx) live() error {
	if t.err != nil {
		return t.err
	}
	if _, closed := t.q.(closedTx); closed || t.q == nil {
		return errTxDone
	}
	return nil
}

// Get returns the fact with id, or nil when there is none.
func (t *ReadTx) Get(id types.FactID) (*types.Fact, error) {
	if err := t.live(); err != nil {
		return nil, err
	}
	f, err := getFactOn(t.q, id)
	return f, t.fail(err)
}

// GetMany returns the facts with ids that exist, in the order asked.
func (t *ReadTx) GetMany(ids []types.FactID) ([]types.Fact, error) {
	if err := t.live(); err != nil {
		return nil, err
	}
	fs, err := getManyOn(t.q, ids)
	return fs, t.fail(err)
}

// FindByDedupKey returns the fact stored under key, or nil.
func (t *ReadTx) FindByDedupKey(key string) (*types.Fact, error) {
	if err := t.live(); err != nil {
		return nil, err
	}
	f, err := findByDedupKeyOn(t.q, key)
	return f, t.fail(err)
}

// Len returns the number of facts.
func (t *ReadTx) Len() (int, error) {
	if err := t.live(); err != nil {
		return 0, err
	}
	n, err := factCountOn(t.q)
	return n, t.fail(err)
}

// MembershipsOf lists the projects a fact belongs to, oldest first.
func (t *ReadTx) MembershipsOf(id types.FactID) ([]Membership, error) {
	if err := t.live(); err != nil {
		return nil, err
	}
	ms, err := membershipsOfOn(t.q, id)
	return ms, t.fail(err)
}

// FactIDsInProjects returns the ids of the facts in any of projects.
func (t *ReadTx) FactIDsInProjects(projects []string) (map[types.FactID]bool, error) {
	if err := t.live(); err != nil {
		return nil, err
	}
	ids, err := factIDsInProjectsOn(t.q, projects)
	return ids, t.fail(err)
}

// Insert stores fact and places it in its project. A fact whose id or
// dedup key the store already holds is refused with ErrExists, which
// ends the unit like any other failure: a caller that expects one looks
// first (Get, FindByDedupKey), which is safe inside the unit.
func (t *Tx) Insert(fact types.Fact) error {
	if err := t.live(); err != nil {
		return err
	}
	if err := insertFactRow(t.q, fact); err != nil {
		var se sqlite3.Error
		if errors.As(err, &se) && se.Code == sqlite3.ErrConstraint &&
			(se.ExtendedCode == sqlite3.ErrConstraintPrimaryKey || se.ExtendedCode == sqlite3.ErrConstraintUnique) {
			err = fmt.Errorf("%w: %w", ErrExists, err)
		}
		return t.fail(err)
	}
	t.inserted++
	return nil
}

// Delete removes a fact and its memberships, and reports whether the
// fact was there.
func (t *Tx) Delete(id types.FactID) (bool, error) {
	if err := t.live(); err != nil {
		return false, err
	}
	ok, err := deleteFactOn(t.q, id)
	return ok, t.fail(err)
}

// SetCallerAgent relabels a fact with the agent that captured it, and
// reports whether the fact changed.
func (t *Tx) SetCallerAgent(id types.FactID, agent string) (bool, error) {
	if err := t.live(); err != nil {
		return false, err
	}
	ok, err := setCallerAgentOn(t.q, id, agent)
	return ok, t.fail(err)
}

// AddMembership places a fact in a project, and reports whether it was
// not there before. A zero ts means now.
func (t *Tx) AddMembership(id types.FactID, project, actor string, ts time.Time) (bool, error) {
	if err := t.live(); err != nil {
		return false, err
	}
	ok, err := addMembershipOn(t.q, id, project, actor, ts)
	return ok, t.fail(err)
}

// RemoveMembership takes a fact out of a project, and reports whether
// it was there.
func (t *Tx) RemoveMembership(id types.FactID, project string) (bool, error) {
	if err := t.live(); err != nil {
		return false, err
	}
	ok, err := removeMembershipOn(t.q, id, project)
	return ok, t.fail(err)
}

// DeleteIfOrphanReplica deletes a fact that arrived as a replica and is
// in no project any more (see FactStore.DeleteIfOrphanReplica), and
// reports whether it did.
func (t *Tx) DeleteIfOrphanReplica(id types.FactID) (bool, error) {
	if err := t.live(); err != nil {
		return false, err
	}
	ok, err := deleteIfOrphanReplicaOn(t.q, id)
	return ok, t.fail(err)
}
