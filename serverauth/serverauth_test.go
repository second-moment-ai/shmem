package serverauth

import (
	"context"
	"errors"
	"testing"
)

// An Identity must survive the trip through the SDK's TokenInfo intact:
// handlers only ever see it on the far side.
func TestTokenVerifier_RoundTripsIdentity(t *testing.T) {
	want := Identity{User: "alice@example.com", Agent: "claude-code", Root: "/data/alice"}
	v := TokenVerifier(StaticKey("k", want))

	info, err := v(context.Background(), "k", nil)
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if info.UserID != want.User {
		t.Errorf("UserID = %q, want %q", info.UserID, want.User)
	}
	if info.Expiration.IsZero() {
		t.Error("Expiration unset; the SDK rejects expired TokenInfo")
	}
	if got := IdentityFromTokenInfo(info); got != want {
		t.Errorf("IdentityFromTokenInfo = %+v, want %+v", got, want)
	}
}

func TestIdentityFromTokenInfo_Nil(t *testing.T) {
	if got := IdentityFromTokenInfo(nil); got != (Identity{}) {
		t.Errorf("nil info = %+v, want zero Identity", got)
	}
}

func TestStaticKey(t *testing.T) {
	v := StaticKey("right", Identity{User: "u"})
	if id, err := v.Verify(context.Background(), "right"); err != nil || id.User != "u" {
		t.Errorf("Verify(right) = (%+v, %v)", id, err)
	}
	for _, tok := range []string{"wrong", "", "righ", "right2"} {
		if _, err := v.Verify(context.Background(), tok); !errors.Is(err, ErrInvalidToken) {
			t.Errorf("Verify(%q) err = %v, want ErrInvalidToken", tok, err)
		}
	}
}
