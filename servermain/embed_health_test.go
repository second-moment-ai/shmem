package servermain

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/warn"
)

// startupLog runs logEmbedHealth and returns what it logged.
func startupLog(t *testing.T, timeout time.Duration) string {
	t.Helper()
	var b strings.Builder
	logEmbedHealth(func(f string, a ...any) { fmt.Fprintf(&b, f+"\n", a...) }, timeout)
	return b.String()
}

func ollamaEmbedEnv(t *testing.T, model string, h http.HandlerFunc) {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	t.Setenv("SHMEM_EMBED_PROVIDER", "ollama")
	t.Setenv("SHMEM_EMBED_MODEL", model+"@"+srv.URL) // own cache entry per server
	t.Setenv("SHMEM_OLLAMA_URL", srv.URL)
	t.Cleanup(func() {
		if e := llm.EmbedderFromEnv(); e != nil {
			llm.RecordEmbedResult(e.ModelID(), nil)
		}
	})
}

// An HTTP server logs every state of its embedder at startup, since its
// callers' results carry no note.
func TestLogEmbedHealth(t *testing.T) {
	t.Run("misconfigured", func(t *testing.T) {
		t.Setenv("SHMEM_EMBED_PROVIDER", "openai")
		t.Setenv("SHMEM_EMBED_MODEL", "")
		got := startupLog(t, time.Second)
		if !strings.Contains(got, "WARNING") || !strings.Contains(got, "has no default model") || !strings.Contains(got, llm.KeywordOnly) {
			t.Errorf("log:\n%s", got)
		}
		// The first recall's warning would repeat the startup line.
		var buf bytes.Buffer
		warn.SetOutput(&buf)
		t.Cleanup(func() { warn.SetOutput(os.Stderr); warn.Reset() })
		llm.WarnEmbedConfig()
		if buf.Len() != 0 {
			t.Errorf("the startup warning printed again at recall:\n%s", buf.String())
		}
	})
	t.Run("off by choice", func(t *testing.T) {
		t.Setenv("SHMEM_EMBED_MODEL", "off")
		if got := startupLog(t, time.Second); !strings.Contains(got, "embeddings are off (SHMEM_EMBED_MODEL=off)") || strings.Contains(got, "WARNING") {
			t.Errorf("log:\n%s", got)
		}
	})
	t.Run("failing server", func(t *testing.T) {
		ollamaEmbedEnv(t, "startup-fail", func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "model not found, try pulling it first", http.StatusNotFound)
		})
		got := startupLog(t, 5*time.Second)
		if !strings.Contains(got, "WARNING") || !strings.Contains(got, llm.KeywordOnly) || !strings.Contains(got, "ollama pull") {
			t.Errorf("log:\n%s", got)
		}
	})
	t.Run("server that never answers", func(t *testing.T) {
		release := make(chan struct{})
		ollamaEmbedEnv(t, "startup-stall", func(w http.ResponseWriter, r *http.Request) { <-release })
		defer close(release)
		got := startupLog(t, 50*time.Millisecond)
		if !strings.Contains(got, "WARNING") || !strings.Contains(got, "no answer within 50ms") {
			t.Errorf("log:\n%s", got)
		}
	})
	t.Run("working server", func(t *testing.T) {
		ollamaEmbedEnv(t, "startup-ok", func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte(`{"embeddings":[[0.1,0.2]]}`))
		})
		if got := startupLog(t, 5*time.Second); !strings.Contains(got, "answers") || strings.Contains(got, "WARNING") {
			t.Errorf("log:\n%s", got)
		}
	})
}
