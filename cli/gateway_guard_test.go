package cli

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/gateway"
	"github.com/second-moment-ai/shmem/internal/llm"
)

// Any web page can aim a request at the gateway; only an OTLP exporter
// should get in. A browser request carries Origin, and a page can't send
// the protobuf content type without a preflight.
func TestGatewayRefusesBrowserRequests(t *testing.T) {
	memDB, err := db.Open(t.TempDir(), llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer memDB.Close()
	ing := &ingestor{memDB: memDB, dedup: gateway.NewDeduper()}
	h := ing.handleLogs("")

	for _, tc := range []struct {
		name, origin, ct string
		want             int
	}{
		{"page, text/plain", "https://evil.example", "text/plain", http.StatusForbidden},
		{"same-origin page, protobuf", "http://127.0.0.1:4318", "application/x-protobuf", http.StatusForbidden},
		{"no origin, text/plain", "", "text/plain", http.StatusUnsupportedMediaType},
		{"no origin, form", "", "application/x-www-form-urlencoded", http.StatusUnsupportedMediaType},
		{"no origin, json", "", "application/json", http.StatusUnsupportedMediaType},
		{"exporter, protobuf", "", "application/x-protobuf", http.StatusOK},
	} {
		req := httptest.NewRequest(http.MethodPost, "/v1/logs", strings.NewReader(""))
		if tc.origin != "" {
			req.Header.Set("Origin", tc.origin)
		}
		req.Header.Set("Content-Type", tc.ct)
		rec := httptest.NewRecorder()
		h(rec, req)
		if rec.Code != tc.want {
			t.Errorf("%s: status %d, want %d (%s)", tc.name, rec.Code, tc.want, strings.TrimSpace(rec.Body.String()))
		}
	}
}
