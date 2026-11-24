package remotedb

import (
	"context"
	"errors"
	"strings"

	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/types"
)

// ErrWhoamiUnsupported reports a remote that predates the whoami tool.
// Callers should degrade to "account identity unknown" rather than fail:
// an older server still shares correctly, it just cannot tell the client
// which account it authenticates as.
var ErrWhoamiUnsupported = errors.New("remote does not support whoami")

// ErrNoAccount reports a remote that authenticates no account: it
// answered whoami, but the request carried no identity (a server run
// without authentication).
var ErrNoAccount = errors.New("remote authenticates no account")

// NamesNoAccount reports whether err, from Account or WhoAmI, is the
// remote's answer that it has no account to name (ErrWhoamiUnsupported
// or ErrNoAccount), as opposed to a failed lookup that says nothing
// about the remote.
func NamesNoAccount(err error) bool {
	return errors.Is(err, ErrWhoamiUnsupported) || errors.Is(err, ErrNoAccount)
}

// Account returns WhoAmI's answer, resolved once per session. Pushes
// need it on every fact, and it cannot change inside a session (it is
// derived from the bearer token), so the round-trip is paid once.
// Failures are cached too: a remote that can't answer won't start
// answering mid-session, and retrying per fact would multiply the
// latency of a large share by a dead call.
func (r *RemoteMemoryDB) Account(ctx context.Context) (string, error) {
	r.accountOnce.Do(func() {
		r.account, r.accountErr = r.WhoAmI(ctx)
	})
	return r.account, r.accountErr
}

// WhoAmI returns the canonical account identity this remote authenticates
// us as — the identity that owns our facts there and that a share is
// authorized against. It is NOT necessarily the local author stamp
// (SHMEM_CALLER_USER), which is routinely device-qualified.
func (r *RemoteMemoryDB) WhoAmI(ctx context.Context) (string, error) {
	out, err := r.CallTool(ctx, "whoami", map[string]any{})
	if err != nil {
		// The MCP SDK surfaces an unregistered tool as an error string
		// rather than a typed error, so match on it to keep older
		// servers usable.
		if isUnknownTool(err) {
			return "", ErrWhoamiUnsupported
		}
		if strings.Contains(err.Error(), "no authenticated identity") {
			return "", ErrNoAccount
		}
		return "", err
	}
	user := strings.TrimSpace(out)
	if user == "" {
		return "", errors.New("remote returned an empty account identity")
	}
	return user, nil
}

func isUnknownTool(err error) bool {
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "unknown tool") ||
		strings.Contains(msg, "tool not found") ||
		strings.Contains(msg, "no such tool") ||
		strings.Contains(msg, "method not found")
}

// canonicalAuthor decides the identity fields to put on the wire for a
// fact we are pushing.
//
// The server requires self-attribution on both caller_user and
// owner_user, and the account identity is the only spelling it can
// verify. Locally, though, caller_user is whatever SHMEM_CALLER_USER
// says — routinely device-qualified ("alice@laptop") — and owner_user
// defaults to it. Sending those verbatim is what made every
// locally-written fact unshareable.
//
// So OUR OWN facts are canonicalized to the account, with the original
// stamp riding along under store.AuthorStampKey so the device
// provenance is not lost in the shared copy. That is not
// re-attribution: it names the same person by the identity the server
// knows them as.
//
// Everything else passes through untouched. The narrowness is the whole
// point: a local store also holds facts OTHER people authored (replicas
// pulled from a shared project), and re-sharing one of those must not
// rewrite its author to us. Rewriting on the mere fact that an author
// differs from our account would launder authorship in exactly the
// direction the server's spoof check exists to prevent — and the server
// cannot catch it, because an own-root push has CrossUser=false and
// skips that check entirely.
//
// A fact is treated as ours only when its author stamp IS this
// machine's stamp and it carries no replica marker. Anything else —
// unknown account, unset stamp, a foreign author, a replica — is sent
// as-is, leaving the server as the authority.
func canonicalAuthor(account, authorStamp string, fact *types.Fact, meta map[string]string) (callerUser, ownerUser string, outMeta map[string]string) {
	callerUser, ownerUser, outMeta = fact.CallerUser, fact.OwnerUser, meta
	if account == "" || authorStamp == "" {
		return callerUser, ownerUser, outMeta
	}
	// Replicas arrived from elsewhere; their author is not ours to
	// restate. The marker is local trust state that never travels
	// (store.ViaKey), which is what makes this check trustworthy.
	if fact.Metadata[store.ViaKey] != "" {
		return callerUser, ownerUser, outMeta
	}
	// Only this machine's own stamp is canonicalized. A fact authored
	// under some other identity is left alone even if it is unmarked.
	if callerUser != authorStamp {
		return callerUser, ownerUser, outMeta
	}
	// Same for ownership: don't claim a fact recorded as someone
	// else's, even when we wrote it.
	if ownerUser != "" && ownerUser != authorStamp && ownerUser != account {
		return callerUser, ownerUser, outMeta
	}
	if callerUser != account {
		if outMeta == nil {
			outMeta = map[string]string{}
		}
		if _, exists := outMeta[store.AuthorStampKey]; !exists {
			outMeta[store.AuthorStampKey] = callerUser
		}
	}
	return account, account, outMeta
}
