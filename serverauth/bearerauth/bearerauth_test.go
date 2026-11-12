package bearerauth

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/second-moment-ai/shmem/serverauth"
)

type fakeProvider struct {
	subs  map[string]Subject
	err   error
	calls int
}

func (f *fakeProvider) Recognizes(token string) bool { return strings.HasPrefix(token, "sk_") }

func (f *fakeProvider) Lookup(_ context.Context, token string) (Subject, error) {
	f.calls++
	if f.err != nil {
		return Subject{}, f.err
	}
	s, ok := f.subs[token]
	if !ok {
		return Subject{}, serverauth.ErrInvalidToken
	}
	return s, nil
}

type fakeAccounts struct{ err error }

func (a fakeAccounts) Resolve(_ context.Context, email string) (serverauth.Identity, error) {
	if a.err != nil {
		return serverauth.Identity{}, a.err
	}
	return serverauth.Identity{User: email, Root: "/users/" + email}, nil
}

func TestVerify(t *testing.T) {
	p := &fakeProvider{subs: map[string]Subject{
		"sk_alice":  {ID: "user_1", Email: "alice@example.com"},
		"sk_agent":  {ID: "user_2", Email: "bob@example.com", Agent: "app-agent"},
		"sk_nomail": {ID: "user_3"},
	}}
	v := New(p, fakeAccounts{})
	ctx := context.Background()

	id, err := v.Verify(ctx, "sk_alice")
	if err != nil || id.User != "alice@example.com" || id.Root != "/users/alice@example.com" {
		t.Fatalf("sk_alice: %+v, %v", id, err)
	}
	if id, _ := v.Verify(ctx, "sk_agent"); id.Agent != "app-agent" {
		t.Errorf("agent label: %+v", id)
	}
	if _, err := v.Verify(ctx, "sk_unknown"); !errors.Is(err, serverauth.ErrInvalidToken) {
		t.Errorf("unknown key: %v", err)
	}
	if _, err := v.Verify(ctx, "sk_nomail"); !errors.Is(err, serverauth.ErrInvalidToken) {
		t.Errorf("no email: %v", err)
	}

	before := p.calls
	if _, err := v.Verify(ctx, "eyJhbGciOi.jwt.token"); !errors.Is(err, serverauth.ErrInvalidToken) {
		t.Errorf("foreign token: %v", err)
	}
	if p.calls != before {
		t.Error("Lookup called for a token the provider doesn't recognize")
	}
}

func TestVerifyFailuresAreUnavailable(t *testing.T) {
	ctx := context.Background()
	v := New(&fakeProvider{err: errors.New("connection refused")}, fakeAccounts{})
	_, err := v.Verify(ctx, "sk_x")
	if errors.Is(err, serverauth.ErrInvalidToken) || !errors.Is(err, serverauth.ErrUnavailable) {
		t.Errorf("provider outage: %v", err)
	}

	v = New(&fakeProvider{subs: map[string]Subject{"sk_a": {ID: "u", Email: "a@example.com"}}}, fakeAccounts{err: errors.New("disk full")})
	_, err = v.Verify(ctx, "sk_a")
	if errors.Is(err, serverauth.ErrInvalidToken) || !errors.Is(err, serverauth.ErrUnavailable) {
		t.Errorf("account db failure: %v", err)
	}
}
