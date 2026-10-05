package serverauth

import (
	"context"
	"errors"
	"log"
)

// Chain returns a Verifier that tries each verifier in order and
// returns the first identity one accepts. Put cheap, local verifiers
// (static keys) before ones that may touch the network (OIDC).
//
// A verifier that fails for a reason other than ErrInvalidToken (an
// unreachable issuer, a broken database) is logged and skipped, so one
// provider's outage does not lock out callers another provider would
// accept. The chain itself only ever fails with ErrInvalidToken,
// carrying the most specific reason a verifier gave (say, an expired
// OIDC token rather than a bare miss in keys.json), so the rejection
// log can say why.
func Chain(vs ...Verifier) Verifier {
	return VerifierFunc(func(ctx context.Context, token string) (Identity, error) {
		rejection := ErrInvalidToken
		for _, v := range vs {
			id, err := v.Verify(ctx, token)
			if err == nil {
				return id, nil
			}
			if !errors.Is(err, ErrInvalidToken) {
				log.Printf("auth: verifier error: %v", err)
				continue
			}
			if err != ErrInvalidToken {
				rejection = err
			}
		}
		return Identity{}, rejection
	})
}

// MergeDirectories returns a Directory listing every account the given
// directories know. When two disagree on an account's root, the earlier
// directory wins and the conflict is logged: an account must resolve
// to one data root everywhere, so a disagreement is an operator error
// worth surfacing, not something to paper over.
func MergeDirectories(ds ...Directory) Directory {
	return directoryFunc(func() map[string]string {
		out := make(map[string]string)
		for _, d := range ds {
			for user, root := range d.Users() {
				if prev, ok := out[user]; ok {
					if prev != root {
						log.Printf("auth: account %q has two data roots (%s, %s); using %s", user, prev, root, prev)
					}
					continue
				}
				out[user] = root
			}
		}
		return out
	})
}

type directoryFunc func() map[string]string

func (f directoryFunc) Users() map[string]string { return f() }
