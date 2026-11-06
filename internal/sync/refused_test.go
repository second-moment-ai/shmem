package sync

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/pending"
	"github.com/second-moment-ai/shmem/internal/remotedb"
	"github.com/second-moment-ai/shmem/internal/remotes"
)

// offlineOrchestrator wires a SyncedMemoryDB whose remote could not be
// dialed, failing with dialErr.
func offlineOrchestrator(t *testing.T, dialErr error) *SyncedMemoryDB {
	t.Helper()
	tmp := t.TempDir()
	local, err := db.Open(filepath.Join(tmp, "local"), llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatalf("local DB open: %v", err)
	}
	t.Cleanup(func() { _ = local.Close() })
	queue, err := pending.Open(filepath.Join(tmp, "pending"))
	if err != nil {
		t.Fatalf("queue open: %v", err)
	}
	t.Cleanup(func() { _ = queue.Close() })
	state, err := LoadState(filepath.Join(tmp, "sync"), "https://remote.example.com/mcp")
	if err != nil {
		t.Fatalf("LoadState: %v", err)
	}
	s, err := New(Config{Local: local, Queue: queue, State: state, DialErr: dialErr})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return s
}

// A remote that refused the credentials is not "offline": pull and push
// report the refusal instead of returning as if there were nothing to do.
func TestRefusedRemote_PullAndPushReportIt(t *testing.T) {
	refused := fmt.Errorf("remotedb: connect: %w: sending \"initialize\": Unauthorized", remotedb.ErrUnauthorized)
	s := offlineOrchestrator(t, refused)

	if err := s.Refused(); !errors.Is(err, remotedb.ErrUnauthorized) {
		t.Errorf("Refused() = %v, want ErrUnauthorized", err)
	}
	if err := s.PullThenRead(context.Background()); !errors.Is(err, remotedb.ErrUnauthorized) {
		t.Errorf("PullThenRead = %v, want ErrUnauthorized", err)
	}
	if err := s.PullBeforeRead(ReadPullBudget); !errors.Is(err, remotedb.ErrUnauthorized) {
		t.Errorf("PullBeforeRead = %v, want ErrUnauthorized", err)
	}
	if _, err := s.FlushPending(context.Background()); !errors.Is(err, remotedb.ErrUnauthorized) {
		t.Errorf("FlushPending = %v, want ErrUnauthorized", err)
	}
}

// A signed-in session that has ended is a refusal too: no token can be
// sent until the next login.
func TestSignedOutRemote_PullAndPushReportIt(t *testing.T) {
	s := offlineOrchestrator(t, fmt.Errorf("remotedb: connect: %w", &remotes.SignedOutError{URL: "https://remote.example.com/mcp"}))

	if err := s.PullThenRead(context.Background()); !errors.Is(err, remotes.ErrSignedOut) {
		t.Errorf("PullThenRead = %v, want ErrSignedOut", err)
	}
	if _, err := s.FlushPending(context.Background()); !errors.Is(err, remotes.ErrSignedOut) {
		t.Errorf("FlushPending = %v, want ErrSignedOut", err)
	}
}

// An unreachable remote keeps the offline contract: reads and pushes
// are quiet no-ops and writes wait in the queue.
func TestUnreachableRemote_StaysQuiet(t *testing.T) {
	s := offlineOrchestrator(t, errors.New("remotedb: connect: dial tcp: connection refused"))

	if err := s.Refused(); err != nil {
		t.Errorf("Refused() = %v, want nil", err)
	}
	if err := s.PullThenRead(context.Background()); err != nil {
		t.Errorf("PullThenRead = %v, want nil", err)
	}
	if _, err := s.FlushPending(context.Background()); err != nil {
		t.Errorf("FlushPending = %v, want nil", err)
	}
}
