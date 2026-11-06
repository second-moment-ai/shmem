package serverauth

import (
	"context"
	"errors"
	"fmt"
	"testing"
)

func TestChain(t *testing.T) {
	miss := VerifierFunc(func(context.Context, string) (Identity, error) { return Identity{}, ErrInvalidToken })
	expired := VerifierFunc(func(context.Context, string) (Identity, error) {
		return Identity{}, fmt.Errorf("%w: token is expired", ErrInvalidToken)
	})
	broken := VerifierFunc(func(context.Context, string) (Identity, error) { return Identity{}, errors.New("db down") })
	ok := StaticKey("k", Identity{User: "u"})

	if id, err := Chain(miss, broken, ok).Verify(context.Background(), "k"); err != nil || id.User != "u" {
		t.Errorf("a later verifier must still accept: (%+v, %v)", id, err)
	}
	_, err := Chain(miss, expired).Verify(context.Background(), "x")
	if !errors.Is(err, ErrInvalidToken) || err.Error() != "invalid token: token is expired" {
		t.Errorf("err = %v; want ErrInvalidToken carrying the specific reason", err)
	}
	// A verifier that could not decide leaves the token unverified,
	// not refused, even when another verifier refused it.
	for _, c := range [][]Verifier{{broken}, {miss, broken}, {broken, expired}} {
		if _, err := Chain(c...).Verify(context.Background(), "x"); err == nil || err.Error() != "db down" {
			t.Errorf("chain with an erroring verifier: err = %v, want the verifier's own error", err)
		}
	}
}

func TestMergeDirectories(t *testing.T) {
	a := directoryFunc(func() map[string]string { return map[string]string{"alice": "/a", "both": "/first"} })
	b := directoryFunc(func() map[string]string { return map[string]string{"bob": "/b", "both": "/second"} })
	got := MergeDirectories(a, b).Users()
	if len(got) != 3 || got["alice"] != "/a" || got["bob"] != "/b" || got["both"] != "/first" {
		t.Errorf("Users() = %v; want union with the earlier directory winning", got)
	}
}
