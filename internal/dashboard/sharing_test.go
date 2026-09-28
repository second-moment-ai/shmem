package dashboard

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// Sharing is off by default and SHMEM_SHARING=off is the explicit kill
// switch. The dashboard's sharing routes must refuse in both states,
// like the MCP tools' localOnly and the CLI verbs.
func TestSharingRoutesRefuseWhenDisabled(t *testing.T) {
	srv, _ := setupDashboardTest(t)

	for _, env := range []string{"", "off"} {
		t.Setenv("SHMEM_SHARING", env)
		for _, path := range []string{"/api/staging", "/api/memories", "/api/shares", "/api/spacelog"} {
			req := httptest.NewRequest(http.MethodGet, path, nil)
			rec := httptest.NewRecorder()
			srv.mux.ServeHTTP(rec, req)
			if rec.Code != http.StatusForbidden {
				t.Errorf("%s with SHMEM_SHARING=%q: got %d, want 403", path, env, rec.Code)
			}
		}
	}
}

// With sharing enabled the same routes serve normally (not 403).
func TestSharingRoutesServeWhenEnabled(t *testing.T) {
	srv, _ := setupDashboardTest(t)
	t.Setenv("SHMEM_SHARING", "on")

	req := httptest.NewRequest(http.MethodGet, "/api/staging", nil)
	rec := httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, req)
	if rec.Code == http.StatusForbidden {
		t.Errorf("/api/staging with sharing on must not be forbidden, got %d", rec.Code)
	}
}
