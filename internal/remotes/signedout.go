package remotes

import (
	"fmt"
	"io"
	"net/url"
	"os"
	"sync/atomic"
)

// Host names a server the way shmem names it to people: its host
// ("shmem.secondmoment.ai"), or the URL as given when it has none.
func Host(serverURL string) string {
	u, err := url.Parse(serverURL)
	if err != nil || u.Host == "" {
		return serverURL
	}
	return u.Host
}

// SignedOutLine is the line a command prints while the server refuses
// this machine's sign-in: memory still works here, it just doesn't
// sync. reading picks the wording for a command that answers from
// memory rather than one that saves to it.
func SignedOutLine(serverURL string, reading bool) string {
	where := "saving on this machine only"
	if reading {
		where = "answering from this machine only"
	}
	return fmt.Sprintf("! signed out of %s: %s. shmem login to sync again", Host(serverURL), where)
}

// signedOutWarned keeps WarnSignedOut to one line per process.
var signedOutWarned atomic.Bool

// signedOutOut is where WarnSignedOut writes; a var for tests.
var signedOutOut io.Writer = os.Stderr

// WarnSignedOut prints SignedOutLine to stderr, once per process, so a
// command that both reads and writes says it once. SHMEM_QUIET
// silences it, like other warnings.
func WarnSignedOut(serverURL string, reading bool) {
	if os.Getenv("SHMEM_QUIET") != "" || !signedOutWarned.CompareAndSwap(false, true) {
		return
	}
	fmt.Fprintln(signedOutOut, SignedOutLine(serverURL, reading))
}

// ResetSignedOutWarning lets a test see WarnSignedOut print again, to w
// (os.Stderr when nil).
func ResetSignedOutWarning(w io.Writer) {
	signedOutWarned.Store(false)
	if w == nil {
		w = os.Stderr
	}
	signedOutOut = w
}
