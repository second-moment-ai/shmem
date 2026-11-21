package llm

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/oauth2"
)

func TestVertexFamily(t *testing.T) {
	cases := map[string]string{
		"claude-haiku-4-5-20251001": "anthropic",
		"Claude-Opus-4-8":           "anthropic", // case-insensitive
		"gemini-2.5-flash":          "gemini",
		"gemini-2.5-pro":            "gemini",
		"":                          "gemini", // default family
		"llama-3.1-70b":             "gemini", // non-claude → gemini encoder
	}
	for model, want := range cases {
		if got := vertexFamily(model); got != want {
			t.Errorf("vertexFamily(%q) = %q, want %q", model, got, want)
		}
	}
}

// NewVertexLLM must fail fast with a clear error when no GCP project is
// configured — before it ever reaches credential resolution, so the message
// points at the right fix regardless of ADC state.
func TestNewVertexLLM_NoProject(t *testing.T) {
	t.Setenv("SHMEM_VERTEX_PROJECT", "")
	t.Setenv("GOOGLE_CLOUD_PROJECT", "")

	_, err := NewVertexLLM("gemini-2.5-flash", 100, "", "")
	if err == nil {
		t.Fatal("expected an error when no GCP project is set, got nil")
	}
	if !strings.Contains(err.Error(), "SHMEM_VERTEX_PROJECT") {
		t.Errorf("error should name SHMEM_VERTEX_PROJECT, got: %v", err)
	}
}

// The Gemini-on-Vertex path reuses GeminiLLM.call but must hit the regional
// aiplatform endpoint (project/location in the path, no ?key=) and carry a GCP
// bearer token. Construct the struct directly to inject a static token source,
// bypassing ADC.
func TestGeminiLLM_VertexEndpointAndAuth(t *testing.T) {
	var gotPath, gotAuth, gotKey string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		gotKey = r.URL.Query().Get("key")
		_, _ = w.Write([]byte(`{
			"candidates": [{
				"content": {
					"parts": [{"text": "  hi from vertex  "}]
				}
			}]
		}`))
	}))
	defer srv.Close()

	g := &GeminiLLM{
		Model:          "gemini-2.5-flash",
		MaxTokens:      100,
		MaxRetries:     2,
		client:         &http.Client{},
		tokenSource:    oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "test-token"}),
		vertexProject:  "my-proj",
		vertexLocation: "us-central1",
		BaseURL:        srv.URL, // stand in for the regional aiplatform host
	}
	g.BaseLLM = BaseLLM{Call: g.call, SummaryChunkSize: 25, SummaryTruncate: 200}

	got, err := g.Generate("ping")
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if got != "hi from vertex" {
		t.Errorf("got %q, want trimmed canned response", got)
	}

	wantPath := "/v1/projects/my-proj/locations/us-central1/publishers/google/models/gemini-2.5-flash:generateContent"
	if gotPath != wantPath {
		t.Errorf("request path = %q, want %q", gotPath, wantPath)
	}
	if gotAuth != "Bearer test-token" {
		t.Errorf("Authorization = %q, want %q", gotAuth, "Bearer test-token")
	}
	if gotKey != "" {
		t.Errorf("Vertex must not send an ?key= API key, got %q", gotKey)
	}

	// identity() must report the vertex provider so error remediation points
	// at the right console/env vars.
	if id := g.identity(); id.provider != "vertex" {
		t.Errorf("identity().provider = %q, want vertex", id.provider)
	}
}

// TestGeminiLLM_RequestIncludesRole pins the fix for the Vertex 400 "Please
// use a valid role" — every content sent must carry role:"user". Vertex's
// generateContent rejects a roleless content; AI Studio tolerated it, which is
// why the original httptest (a permissive stub) missed the bug. This asserts on
// the actual outgoing body so it can't regress on either provider.
func TestGeminiLLM_RequestIncludesRole(t *testing.T) {
	var body []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ = io.ReadAll(r.Body)
		_, _ = w.Write([]byte(`{"candidates":[{"content":{"parts":[{"text":"ok"}]}}]}`))
	}))
	defer srv.Close()

	g, err := NewGeminiLLM("test-model", "test-key", 100)
	if err != nil {
		t.Fatalf("NewGeminiLLM: %v", err)
	}
	g.BaseURL = srv.URL
	if _, err := g.Generate("ping"); err != nil {
		t.Fatalf("Generate: %v", err)
	}

	var req geminiRequest
	if err := json.Unmarshal(body, &req); err != nil {
		t.Fatalf("unmarshal request body: %v", err)
	}
	if len(req.Contents) == 0 {
		t.Fatal("request had no contents")
	}
	if req.Contents[0].Role != "user" {
		t.Errorf("contents[0].role = %q, want \"user\" (Vertex 400s without it)", req.Contents[0].Role)
	}
}

// SHMEM_QA_MODEL=claude without a location goes to the global endpoint,
// which serves both its models; us-central1, the Gemini default, serves
// neither. A location the user set always wins.
func TestVertexLocation_ClaudeDefaultsToGlobal(t *testing.T) {
	t.Setenv("SHMEM_VERTEX_LOCATION", "")
	t.Setenv("GOOGLE_CLOUD_LOCATION", "")
	if got := vertexLocation(VertexClaudeModel, ""); got != "global" {
		t.Errorf("claude, nothing set: %q, want global", got)
	}
	if got := vertexLocation("gemini-3.8-flash", ""); got != defaultVertexLocation {
		t.Errorf("gemini, nothing set: %q, want %q", got, defaultVertexLocation)
	}
	t.Setenv("SHMEM_VERTEX_LOCATION", "us-east5")
	if got := vertexLocation(VertexClaudeModel, ""); got != "us-east5" {
		t.Errorf("claude, SHMEM_VERTEX_LOCATION=us-east5: %q", got)
	}
}

// SHMEM_QA_MODEL=claude on Vertex picks shmem's default Claude with the
// same once-only fallback the Bedrock default has.
func TestNewVertexLLM_ClaudeDefaultHasFallback(t *testing.T) {
	creds := filepath.Join(t.TempDir(), "adc.json")
	if err := os.WriteFile(creds, []byte(`{"type":"authorized_user","client_id":"x","client_secret":"y","refresh_token":"z"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", creds)

	l, err := NewVertexLLM(VertexClaudeModel, 100, "proj", "global")
	if err != nil {
		t.Fatalf("NewVertexLLM: %v", err)
	}
	a, ok := l.(*AnthropicLLM)
	if !ok {
		t.Fatalf("NewVertexLLM(%q) = %T, want *AnthropicLLM", VertexClaudeModel, l)
	}
	if a.Model != defaultVertexClaudeModel || a.fallbackModel != fallbackVertexClaudeModel {
		t.Errorf("model %q fallback %q, want %q then %q", a.Model, a.fallbackModel, defaultVertexClaudeModel, fallbackVertexClaudeModel)
	}

	// A claude* model the user named gets no fallback.
	l, err = NewVertexLLM("claude-sonnet-5-5", 100, "proj", "global")
	if err != nil {
		t.Fatal(err)
	}
	if fb := l.(*AnthropicLLM).fallbackModel; fb != "" {
		t.Errorf("a named model got fallback %q", fb)
	}
}

// Vertex's refusal of a partner model it doesn't serve here is a missing
// model, which is what triggers the fallback.
func TestAnthropicLLM_FallsBackOnVertexMissingModel(t *testing.T) {
	srv, seen := fakeMessages(t, map[string]bool{defaultVertexClaudeModel: true}, 404,
		`{"error":{"code":404,"message":"Publisher Model `+"`projects/p/locations/us-east5/publishers/anthropic/models/claude-haiku-5-5`"+` not found.","status":"NOT_FOUND"}}`)
	a := fakeAnthropicLLM(srv, defaultVertexClaudeModel, fallbackVertexClaudeModel)
	a.Provider = "vertex"
	if _, err := a.Generate("hi"); err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if got := seen(); len(got) != 2 || got[1] != fallbackVertexClaudeModel {
		t.Errorf("models requested = %v, want the default then %s", got, fallbackVertexClaudeModel)
	}
}

func TestAnthropicLLM_ExpiredGoogleLoginIsAuth(t *testing.T) {
	a := &AnthropicLLM{Model: "claude-haiku-5-5", Provider: "vertex"}
	pe := a.classify(errors.New(`Post "https://aiplatform.googleapis.com/v1/projects/p/locations/global/publishers/anthropic/models/claude-haiku-5-5:rawPredict": oauth2: "invalid_grant" "reauth related error (invalid_rapt)"`))
	if pe.Kind != KindAuth {
		t.Fatalf("Kind = %v, want auth: retrying can't fix an expired login", pe.Kind)
	}
	msg := pe.Error()
	if !strings.Contains(msg, "gcloud auth application-default login") || strings.Contains(msg, "API key") {
		t.Errorf("remediation should point at a Google login, not an API key:\n%s", msg)
	}
}
