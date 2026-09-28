package remotedb

import (
	"testing"

	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/types"
)

func TestCanonicalAuthor(t *testing.T) {
	// The local machine's author stamp. Only this value is ever
	// canonicalized; see the laundering cases below.
	const stamp = "sparks@sandcircle"

	tests := []struct {
		name        string
		account     string
		authorStamp string
		fact        types.Fact
		meta        map[string]string
		wantCaller  string
		wantOwner   string
		wantStamped string // expected store.AuthorStampKey value ("" = absent)
	}{
		{
			// Re-sharing a fact SOMEONE ELSE wrote must not rewrite its
			// author to us. An own-root push has CrossUser=false, so the
			// server's spoof check never runs — the client is the only
			// thing standing between a replica and laundered authorship.
			name:        "foreign author is never canonicalized",
			account:     "sparks",
			authorStamp: stamp,
			fact:        types.Fact{CallerUser: "alice", OwnerUser: "alice"},
			wantCaller:  "alice",
			wantOwner:   "alice",
		},
		{
			// Same protection via the replica marker, which is local
			// trust state and never travels.
			name:        "replica is never canonicalized",
			account:     "sparks",
			authorStamp: stamp,
			fact: types.Fact{
				CallerUser: stamp,
				OwnerUser:  stamp,
				Metadata:   map[string]string{store.ViaKey: store.ViaSweep},
			},
			wantCaller: stamp,
			wantOwner:  stamp,
		},
		{
			// Without a known local stamp there is no way to tell our
			// own facts from anyone else's, so canonicalize nothing.
			name:       "unset author stamp canonicalizes nothing",
			account:    "sparks",
			fact:       types.Fact{CallerUser: stamp, OwnerUser: stamp},
			wantCaller: stamp,
			wantOwner:  stamp,
		},
		{
			// We wrote it, but it is recorded as someone else's: don't
			// claim ownership.
			name:        "foreign owner is not claimed",
			account:     "sparks",
			authorStamp: stamp,
			fact:        types.Fact{CallerUser: stamp, OwnerUser: "alice"},
			wantCaller:  stamp,
			wantOwner:   "alice",
		},
		{
			// The bug this whole change exists for: a device-qualified
			// local stamp must not be sent verbatim, or the server
			// refuses the share.
			name:        "device-qualified stamp is canonicalized and preserved",
			account:     "sparks",
			authorStamp: stamp,
			fact:        types.Fact{CallerUser: stamp, OwnerUser: stamp},
			wantCaller:  "sparks",
			wantOwner:   "sparks",
			wantStamped: stamp,
		},
		{
			// Nothing to preserve when the stamp already matches: no
			// metadata noise on the common path.
			name:        "matching stamp adds no metadata",
			account:     "sparks",
			authorStamp: "sparks",
			fact:        types.Fact{CallerUser: "sparks", OwnerUser: "sparks"},
			wantCaller:  "sparks",
			wantOwner:   "sparks",
		},
		{
			// An account id may itself contain "@". Canonicalizing must
			// not try to parse it apart.
			name:        "email-shaped account is used whole",
			account:     "dan@secondmoment.ai",
			authorStamp: "dan@laptop",
			fact:        types.Fact{CallerUser: "dan@laptop", OwnerUser: "dan@laptop"},
			wantCaller:  "dan@secondmoment.ai",
			wantOwner:   "dan@secondmoment.ai",
			wantStamped: "dan@laptop",
		},
		{
			// Unknown account (older remote, or whoami failed): pass
			// through untouched and let the server be the authority.
			name:        "unknown account passes fields through",
			account:     "",
			authorStamp: stamp,
			fact:        types.Fact{CallerUser: stamp, OwnerUser: stamp},
			wantCaller:  stamp,
			wantOwner:   stamp,
		},
		{
			name:        "existing stamp is not clobbered",
			account:     "sparks",
			authorStamp: stamp,
			fact:        types.Fact{CallerUser: stamp},
			meta:        map[string]string{store.AuthorStampKey: "someone@elsewhere"},
			wantCaller:  "sparks",
			wantOwner:   "sparks",
			wantStamped: "someone@elsewhere",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			caller, owner, meta := canonicalAuthor(tc.account, tc.authorStamp, &tc.fact, tc.meta)
			if caller != tc.wantCaller {
				t.Errorf("caller_user = %q, want %q", caller, tc.wantCaller)
			}
			if owner != tc.wantOwner {
				t.Errorf("owner_user = %q, want %q", owner, tc.wantOwner)
			}
			got := meta[store.AuthorStampKey]
			if got != tc.wantStamped {
				t.Errorf("%s = %q, want %q", store.AuthorStampKey, got, tc.wantStamped)
			}
		})
	}
}

func TestIsUnknownTool(t *testing.T) {
	if !isUnknownTool(errString("unknown tool: whoami")) {
		t.Error("should match an unregistered tool")
	}
	if isUnknownTool(errString("connection refused")) {
		t.Error("should not match an unrelated failure")
	}
}

type errString string

func (e errString) Error() string { return string(e) }
