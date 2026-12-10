package remotedb

import (
	"context"
	"errors"
	"testing"

	"github.com/second-moment-ai/shmem/internal/remotes"
)

// The token goes out on every connection, so the https rule holds there
// too: a plain-http remote saved before the rule, or written into
// remotes.json by hand, gets no credential.
func TestNewRefusesPlainHTTP(t *testing.T) {
	t.Setenv("SHMEM_ALLOW_HTTP_REMOTE", "")
	_, err := New(context.Background(), Config{URL: "http://shmem.example.com/mcp", Token: "secret"})
	if !errors.Is(err, remotes.ErrInvalidURL) {
		t.Fatalf("New over plain http: err = %v, want ErrInvalidURL", err)
	}
}
