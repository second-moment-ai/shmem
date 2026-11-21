package dashboard

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestRunningURL(t *testing.T) {
	t.Setenv("SHMEM_ROOT", t.TempDir())
	if got := RunningURL(); got != "" {
		t.Fatalf("no dashboard recorded: RunningURL = %q", got)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/config" {
			w.WriteHeader(http.StatusOK)
			return
		}
		http.NotFound(w, r)
	}))
	done := RecordRunning(srv.URL)
	if got := RunningURL(); got != srv.URL {
		t.Errorf("running dashboard: RunningURL = %q, want %q", got, srv.URL)
	}

	// A recorded dashboard that stopped answering isn't linked to.
	srv.Close()
	if got := RunningURL(); got != "" {
		t.Errorf("stopped dashboard: RunningURL = %q, want none", got)
	}
	done()
	if _, ok := readRunning(runningPath()); ok {
		t.Error("the record should be removed on shutdown")
	}
}

func TestFactURL(t *testing.T) {
	if got := FactURL("http://127.0.0.1:8706/", "8f2c1a3b-0000-4000-8000-000000000001"); got != "http://127.0.0.1:8706/#/fact/8f2c1a3b-0000-4000-8000-000000000001" {
		t.Errorf("FactURL = %q", got)
	}
}
