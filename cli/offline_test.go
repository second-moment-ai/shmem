package cli

import (
	"context"
	"errors"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/login"
	"github.com/second-moment-ai/shmem/internal/types"
)

// deadServerURL is a loopback URL nothing listens on.
func deadServerURL(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	return "http://" + addr + "/mcp"
}

// wantUnreachable checks err says plainly that the server can't be
// reached, naming its host, not the raw dial error.
func wantUnreachable(t *testing.T, what string, err error, url string) {
	t.Helper()
	var u *login.UnreachableError
	if !errors.As(err, &u) {
		t.Fatalf("%s: err = %v, want login.UnreachableError", what, err)
	}
	if msg := err.Error(); !strings.Contains(msg, "can't reach "+login.HostOf(url)) || strings.Contains(msg, "dial tcp") {
		t.Errorf("%s: message %q", what, msg)
	}
}

// With the server down, push must not report a clean drain: it says
// the server can't be reached, that the memories stay queued, and
// fails.
func TestPushQueue_ServerDownFails(t *testing.T) {
	url := deadServerURL(t)
	configureRemote(t, url)
	memDB := seedLocal(t, 0)
	synced, closer := openHostedSyncFor(memDB, "")
	if synced == nil {
		t.Fatal("no hosted sync")
	}
	if _, err := synced.QueueFacts([]types.Fact{{ID: types.NewFactID(), Content: "saved offline", Source: types.SourceUser, Timestamp: time.Now()}}); err != nil {
		t.Fatal(err)
	}
	closer()

	err := runPushQueue("", 5*time.Second, strandedMode{})
	wantUnreachable(t, "push", err, url)
	if !strings.Contains(err.Error(), "1 memory still queued") {
		t.Errorf("push: %q doesn't say the memories stay queued", err)
	}
}

func TestPullSinceCursor_ServerDownFails(t *testing.T) {
	url := deadServerURL(t)
	configureRemote(t, url)
	_ = seedLocal(t, 0)
	_, err := pullSinceCursor("", 5*time.Second, true, nil)
	wantUnreachable(t, "pull", err, url)
}

func TestPushAll_ServerDownSaysUnreachable(t *testing.T) {
	url := deadServerURL(t)
	configureRemote(t, url)
	_ = seedLocal(t, 2)
	wantUnreachable(t, "push --all", runPushAll("", 100, 1, nil), url)
}

func TestPullAll_ServerDownSaysUnreachable(t *testing.T) {
	url := deadServerURL(t)
	configureRemote(t, url)
	_ = seedLocal(t, 0)
	wantUnreachable(t, "pull --all", runPullAll("", 5*time.Second, ""), url)
}

func TestSyncIgnoreRules_ServerDownSaysUnreachable(t *testing.T) {
	url := deadServerURL(t)
	configureRemote(t, url)
	_ = seedLocal(t, 0)
	_, err := syncIgnoreRules(context.Background(), true)
	wantUnreachable(t, ".shmemignore sync", err, url)
}

// --stranded queues this machine's never-pushed facts even with the
// server down, since queuing needs no server, and the unreachable error
// counts them among what stays queued.
func TestPushStranded_ServerDownStillQueues(t *testing.T) {
	url := deadServerURL(t)
	configureRemote(t, url)
	_ = seedLocal(t, 2)
	err := runPushQueue("", 5*time.Second, strandedMode{on: true, yes: true})
	wantUnreachable(t, "push --stranded", err, url)
	if !strings.Contains(err.Error(), "2 memories still queued") {
		t.Errorf("push --stranded: %q, want the 2 stranded facts queued", err)
	}
}
