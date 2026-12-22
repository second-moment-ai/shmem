package loginflow

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/login"
)

// An account that is being set up is waited for, for a bounded time.
func TestLocate_WaitsWhileProvisioning(t *testing.T) {
	origWait, origPoll := provisionWait, provisionPoll
	provisionWait, provisionPoll = 2*time.Second, 5*time.Millisecond
	t.Cleanup(func() { provisionWait, provisionPoll = origWait, origPoll })

	var calls, readyAt atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if n := calls.Add(1); readyAt.Load() == 0 || n < readyAt.Load() {
			w.Write([]byte(`{"status":"provisioning"}`))
			return
		}
		w.Write([]byte(`{"status":"ready","mcp_url":"https://eu.example.com/mcp"}`))
	}))
	defer srv.Close()
	plan, g := &login.Plan{AccountService: srv.URL}, &login.Grant{AccessToken: "tok"}

	readyAt.Store(3)
	got, err := locate(context.Background(), plan, g)
	if err != nil || got != "https://eu.example.com/mcp" || calls.Load() != 3 {
		t.Errorf("locate = %q, %v after %d calls", got, err, calls.Load())
	}

	readyAt.Store(0)
	provisionWait = 30 * time.Millisecond
	if _, err := locate(context.Background(), plan, g); err == nil || !strings.Contains(err.Error(), "still being set up") {
		t.Errorf("never ready: err = %v", err)
	}
}
