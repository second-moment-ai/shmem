// Package llm — VertexLLM: Gemini and Claude via Google Vertex AI.
package llm

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	anthropic "github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
	"github.com/anthropics/anthropic-sdk-go/vertex"
	"golang.org/x/oauth2/google"
)

const (
	// defaultVertexModel is used when SHMEM_QA_MODEL / SHMEM_LLM_MODEL is
	// unset. Gemini is the natural default on Google's own platform, and it
	// follows the Gemini API default; users wanting Claude-on-Vertex set
	// the model to VertexClaudeModel, or pin a claude* model.
	defaultVertexModel = DefaultGeminiModel

	// VertexClaudeModel, as SHMEM_QA_MODEL / SHMEM_LLM_MODEL, picks shmem's
	// default Claude on Vertex, as Bedrock's unset model does there:
	// defaultVertexClaudeModel, falling back once to
	// fallbackVertexClaudeModel if Vertex refuses it. Google serves Haiku
	// 5.5 from fewer locations than Haiku 4.5, and a project enables each
	// partner model separately, so a project or location without the newer
	// model still gets a working default.
	VertexClaudeModel         = "claude"
	defaultVertexClaudeModel  = "claude-haiku-5-5"
	fallbackVertexClaudeModel = "claude-haiku-4-5@20251001"

	// defaultVertexLocation is the region used when SHMEM_VERTEX_LOCATION /
	// GOOGLE_CLOUD_LOCATION is unset. Claude models are only served from a
	// subset of regions (e.g. us-east5), so a named claude* model needs the
	// location set explicitly. VertexClaudeModel instead defaults to
	// defaultVertexClaudeLocation, the global endpoint, which serves both
	// of its models.
	defaultVertexLocation       = "us-central1"
	defaultVertexClaudeLocation = "global"

	// vertexCloudScope is the OAuth2 scope Vertex requires. External-account
	// (workload identity federation) credentials fail to mint tokens without
	// an explicit scope, so we always pass it.
	vertexCloudScope = "https://www.googleapis.com/auth/cloud-platform"
)

// vertexFamily reports which request encoding a Vertex model needs: the
// Anthropic Messages machinery for claude* models, or Gemini generateContent
// for everything else. Kept pure (no I/O) so provider routing is unit-testable
// without GCP credentials.
func vertexFamily(model string) string {
	if strings.HasPrefix(strings.ToLower(model), "claude") {
		return "anthropic"
	}
	return "gemini"
}

// NewVertexLLM builds an LLM backed by Google Vertex AI. Vertex serves two
// model families shmem supports — Gemini (Google) and Claude (Anthropic) —
// under one GCP project + location with GCP-native auth. The model name
// selects the family (see vertexFamily): a claude* model routes through the
// Anthropic Messages machinery (mirroring bedrock.go), everything else uses
// the Vertex generateContent endpoint reusing GeminiLLM.
//
// project resolves from the argument, then SHMEM_VERTEX_PROJECT, then
// GOOGLE_CLOUD_PROJECT. location resolves from the argument, then
// SHMEM_VERTEX_LOCATION, then GOOGLE_CLOUD_LOCATION, then us-central1
// (global for VertexClaudeModel).
// Credentials come from Application Default Credentials:
// GOOGLE_APPLICATION_CREDENTIALS (a service-account JSON), `gcloud auth
// application-default login`, or GCE/GKE workload identity.
func NewVertexLLM(model string, maxTokens int, project, location string) (LLM, error) {
	if model == "" {
		model = defaultVertexModel
	}
	if project == "" {
		project = firstNonEmpty(os.Getenv("SHMEM_VERTEX_PROJECT"), os.Getenv("GOOGLE_CLOUD_PROJECT"))
	}
	if project == "" {
		return nil, fmt.Errorf("no GCP project for vertex provider: set SHMEM_VERTEX_PROJECT (and SHMEM_VERTEX_LOCATION)")
	}
	location = vertexLocation(model, location)

	if strings.EqualFold(model, VertexClaudeModel) {
		a, err := newVertexAnthropic(defaultVertexClaudeModel, maxTokens, project, location)
		if err != nil {
			return nil, err
		}
		a.fallbackModel = fallbackVertexClaudeModel
		return a, nil
	}
	if vertexFamily(model) == "anthropic" {
		return newVertexAnthropic(model, maxTokens, project, location)
	}
	return newVertexGemini(model, maxTokens, project, location)
}

// vertexLocation resolves the Vertex location for model: the argument,
// then SHMEM_VERTEX_LOCATION, then GOOGLE_CLOUD_LOCATION, then the
// default, which for VertexClaudeModel is the global endpoint.
func vertexLocation(model, location string) string {
	def := defaultVertexLocation
	if strings.EqualFold(model, VertexClaudeModel) {
		def = defaultVertexClaudeLocation
	}
	return firstNonEmpty(location, os.Getenv("SHMEM_VERTEX_LOCATION"), os.Getenv("GOOGLE_CLOUD_LOCATION"), def)
}

// newVertexAnthropic serves Claude models on Vertex. Vertex speaks the same
// Messages API as the first-party Anthropic API and Bedrock, so this reuses
// AnthropicLLM's request/retry logic wholesale — only client construction
// differs (the SDK's vertex backend rewrites the URL/body and signs with a
// GCP token). We resolve credentials ourselves and call vertex.WithCredentials
// rather than vertex.WithGoogleAuth, which PANICS when ADC is missing; this
// way a missing-credentials setup returns a clean error.
func newVertexAnthropic(model string, maxTokens int, project, location string) (*AnthropicLLM, error) {
	if maxTokens <= 0 {
		maxTokens = 512
	}
	ctx := context.Background()
	creds, err := google.FindDefaultCredentials(ctx, vertexCloudScope)
	if err != nil {
		return nil, fmt.Errorf("vertex: no GCP credentials — set GOOGLE_APPLICATION_CREDENTIALS to a service-account key or run `gcloud auth application-default login`: %w", err)
	}
	client := anthropic.NewClient(
		option.WithMaxRetries(3),
		vertex.WithCredentials(ctx, location, project, creds),
	)
	a := &AnthropicLLM{
		Model:      model,
		MaxTokens:  maxTokens,
		MaxRetries: 3,
		Provider:   "vertex",
		client:     client,
	}
	a.BaseLLM = BaseLLM{
		Call:             a.call,
		SummaryChunkSize: 25,
		SummaryTruncate:  200,
	}
	return a, nil
}

// newVertexGemini serves Gemini models on Vertex. The request/response schema
// is identical to the AI-Studio Gemini API, so this reuses GeminiLLM's call
// loop; only the endpoint (regional aiplatform host + project/location path)
// and auth (a GCP bearer token instead of an API-key query param) differ. Both
// are handled in GeminiLLM.call when tokenSource is set.
func newVertexGemini(model string, maxTokens int, project, location string) (*GeminiLLM, error) {
	if maxTokens <= 0 {
		maxTokens = 2048
	}
	ctx := context.Background()
	creds, err := google.FindDefaultCredentials(ctx, vertexCloudScope)
	if err != nil {
		return nil, fmt.Errorf("vertex: no GCP credentials — set GOOGLE_APPLICATION_CREDENTIALS to a service-account key or run `gcloud auth application-default login`: %w", err)
	}
	g := &GeminiLLM{
		Model:          model,
		MaxTokens:      maxTokens,
		MaxRetries:     6,
		client:         &http.Client{Timeout: 5 * time.Minute},
		tokenSource:    creds.TokenSource,
		vertexProject:  project,
		vertexLocation: location,
	}
	g.BaseLLM = BaseLLM{
		Call:             g.call,
		SummaryChunkSize: 25,
		SummaryTruncate:  200,
	}
	return g, nil
}
