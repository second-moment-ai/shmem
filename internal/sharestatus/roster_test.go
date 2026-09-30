package sharestatus

import (
	"context"
	"errors"
	"reflect"
	"testing"
)

type fakeConn struct {
	own      map[string][]string // project → groups; missing = error
	foreign  map[string][]string
	complete bool
	members  map[string][]string
	calls    int
}

func (f *fakeConn) ProjectGroups(_ context.Context, project string) ([]string, error) {
	f.calls++
	g, ok := f.own[project]
	if !ok {
		return nil, errors.New("timeout")
	}
	return g, nil
}

func (f *fakeConn) SharedProjectGroups(context.Context) (map[string][]string, bool, error) {
	f.calls++
	return f.foreign, f.complete, nil
}

func (f *fakeConn) GroupMembers(_ context.Context, group string) ([]string, error) {
	f.calls++
	return f.members[group], nil
}

func (f *fakeConn) Close() error { return nil }

func serverRoster(conn *fakeConn) *ServerRoster {
	return &ServerRoster{members: map[string][]string{}, dial: func(context.Context) (rosterConn, error) { return conn, nil }}
}

func TestRosterAsksServerForOwnGrants(t *testing.T) {
	// The server, not the local mirror, names an own project's groups:
	// a grant made from another machine never reaches the mirror.
	conn := &fakeConn{
		own:     map[string][]string{"team": {"g/a", "g/b"}, "fresh": nil},
		members: map[string][]string{"g/a": {"dan", "alice"}, "g/b": {"jo"}},
	}
	r := serverRoster(conn)
	readers, ok := r.Readers("team")
	if !ok || !reflect.DeepEqual(readers, []string{"dan", "alice", "jo"}) {
		t.Errorf("team readers = %v %v", readers, ok)
	}
	// Never seen by the server (ProjectGroups answers nil, nil): no one.
	if readers, ok := r.Readers("fresh"); !ok || len(readers) != 0 {
		t.Errorf("fresh readers = %v %v, want none, complete", readers, ok)
	}
}

func TestRosterFailureIsIncompleteForTheRestOfTheRender(t *testing.T) {
	conn := &fakeConn{own: map[string][]string{"later": {"g/a"}}, members: map[string][]string{"g/a": {"dan"}}}
	r := serverRoster(conn)
	if _, ok := r.Readers("broken"); ok {
		t.Fatal("a failed project_info must not read as no grants")
	}
	calls := conn.calls
	if _, ok := r.Readers("later"); ok {
		t.Error("after a failure the shared deadline is suspect: later spaces are incomplete too")
	}
	if conn.calls != calls {
		t.Error("a dead roster should stop calling the server")
	}
}

func TestRosterIncompleteForeignListing(t *testing.T) {
	conn := &fakeConn{
		foreign: map[string][]string{"alice/infra": {"alice/ops"}},
		members: map[string][]string{"alice/ops": {"alice", "dan"}},
	}
	r := serverRoster(conn)
	readers, ok := r.Readers("alice/infra")
	if !ok || !reflect.DeepEqual(readers, []string{"alice", "alice", "dan"}) {
		t.Errorf("listed ref readers = %v %v (owner plus members)", readers, ok)
	}
	if _, ok := r.Readers("jo/notes"); ok {
		t.Error("a ref missing from an incomplete listing is unknown, not ungranted")
	}

	conn.complete = true
	r = serverRoster(conn)
	if readers, ok := r.Readers("jo/notes"); !ok || !reflect.DeepEqual(readers, []string{"jo"}) {
		t.Errorf("missing from a complete listing = %v %v, want just the owner", readers, ok)
	}
}
