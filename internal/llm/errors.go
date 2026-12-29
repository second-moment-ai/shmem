// Package llm — provider error taxonomy.
//
// Every provider we talk to fails in the same handful of ways: the model
// name is wrong or retired, the key is bad, the account is out of
// credit, we're being throttled, or the service is down. Before this
// file each provider surfaced those as an untyped
// `fmt.Errorf("<provider> returned status %d: %s", status, body)`, which
// meant:
//
//   - The user saw a raw HTTP body and had to know that an OpenAI 404
//     means "your model string is dead", not "shmem is broken".
//   - Nothing could tell a retryable failure from a permanent one, so a
//     dead model name burned the full retry ladder before failing.
//   - Nothing upstream could ask "is this specifically a model
//     problem?" to render remediation or degrade gracefully.
//
// The motivating incident: a user pinned SHMEM_QA_MODEL to a chat
// snapshot, the provider retired it months later, and every read started
// 404ing while `shmem admin status` still printed "Setup: OK". The
// failure was config-side but shmem gave no hint of that.
package llm

import (
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"

	"github.com/second-moment-ai/shmem/internal/config"
)

// Role labels which of shmem's two LLM slots a client fills. It exists
// only to make error messages actionable: naming the exact env var to
// edit is the difference between a fix and a support thread.
type Role string

const (
	// RoleUnknown is the zero value — used by direct NewLLM callers
	// (benchmarks, tests) that don't come through the env resolvers.
	RoleUnknown Role = ""
	// RoleQA is the synthesis LLM (SHMEM_QA_MODEL), used by ask/recall.
	RoleQA Role = "QA"
	// RoleRouting is the routing/classification LLM (SHMEM_LLM_MODEL).
	RoleRouting Role = "routing"
)

// ErrKind is a provider-agnostic failure category. The point of
// collapsing five providers' error vocabularies into one enum is that
// callers (retry ladders, `shmem admin status`, the QA pipeline's
// degradation path) can branch on cause instead of pattern-matching
// strings themselves.
type ErrKind string

const (
	// KindModelNotFound means the provider rejected the model name:
	// it never existed, it was retired, or this key has no access to
	// it. All three have the same fix — change the model string — so
	// they share one kind, with the provider's own wording in Detail.
	KindModelNotFound ErrKind = "model_not_found"
	// KindAuth means the credential was missing, malformed, or revoked.
	KindAuth ErrKind = "auth"
	// KindForbidden means the credential was accepted but the account or
	// project may not make this call: a missing IAM role, a region the
	// provider doesn't serve, or a project setting the model requires.
	// Signing in again won't help; the provider's detail names the fix.
	KindForbidden ErrKind = "forbidden"
	// KindQuota means the account is out of credit/quota. Retrying
	// won't help; only billing will.
	KindQuota ErrKind = "quota"
	// KindRateLimit means we're being throttled. Retryable.
	KindRateLimit ErrKind = "rate_limit"
	// KindEndpoint means the HTTP path itself 404'd — almost always a
	// bad SHMEM_OPENAI_BASE_URL pointed at a non-OpenAI-shaped API,
	// which is easy to confuse with a dead model if you only look at
	// the status code.
	KindEndpoint ErrKind = "endpoint"
	// KindBadRequest means the provider rejected our request shape
	// (unsupported parameter, oversized prompt, content filter).
	KindBadRequest ErrKind = "bad_request"
	// KindServer means a 5xx. Retryable.
	KindServer ErrKind = "server"
	// KindNetwork means we never got an HTTP response. Retryable.
	KindNetwork ErrKind = "network"
	// KindUnknown is the fallback — carry the raw detail through.
	KindUnknown ErrKind = "unknown"
)

// Terminal reports whether retrying the identical request could ever
// succeed. Providers consult this before spending their retry ladder:
// six exponentially-backed-off attempts at a model that no longer
// exists is ~63s of sleeping to arrive at the same 404.
func (k ErrKind) Terminal() bool {
	switch k {
	case KindModelNotFound, KindAuth, KindForbidden, KindQuota, KindEndpoint, KindBadRequest:
		return true
	default:
		return false
	}
}

// ProviderError is a structured LLM provider failure. It implements
// error with a multi-line message: line 1 states what happened, the
// indented lines that follow say what to do about it. Callers that want
// to branch on cause use errors.As + Kind.
type ProviderError struct {
	Provider string   // "openai", "anthropic", "gemini", "ollama", …
	Model    string   // the model string we sent
	Role     Role     // which slot this client fills, when known
	Kind     ErrKind  // failure category
	Status   int      // HTTP status, 0 when there wasn't one
	Detail   string   // the provider's own message, trimmed
	Endpoint string   // request URL, when a base-URL misconfig is plausible
	Alt      []string // live model ids worth trying (best-effort, may be empty)
	Err      error    // wrapped cause, when there is one
}

func (e *ProviderError) Unwrap() error { return e.Err }

// Retryable is the inverse of Kind.Terminal, exposed on the error so
// retry loops don't need to reach through to the kind.
func (e *ProviderError) Retryable() bool { return !e.Kind.Terminal() }

// Error renders the failure plus remediation. Keep the first line short
// enough to read in a hook's stderr tail; put the detail last so the
// actionable part isn't pushed off-screen by a long provider payload.
func (e *ProviderError) Error() string {
	var b strings.Builder

	switch e.Kind {
	case KindModelNotFound:
		fmt.Fprintf(&b, "%s rejected model %q: no such model — it does not exist, has been retired, or this API key has no access to it", e.Provider, e.Model)
	case KindAuth:
		fmt.Fprintf(&b, "%s rejected our credentials", e.Provider)
	case KindForbidden:
		fmt.Fprintf(&b, "%s accepted our credentials but refused the request", e.Provider)
	case KindQuota:
		fmt.Fprintf(&b, "%s account is out of quota or credit", e.Provider)
	case KindRateLimit:
		fmt.Fprintf(&b, "%s rate-limited the request", e.Provider)
	case KindEndpoint:
		fmt.Fprintf(&b, "%s returned 404 for the API path itself (not the model)", e.Provider)
	case KindNetwork:
		fmt.Fprintf(&b, "could not reach %s", e.Provider)
	default:
		fmt.Fprintf(&b, "%s call failed", e.Provider)
	}
	if e.Status != 0 {
		fmt.Fprintf(&b, " (HTTP %d)", e.Status)
	}

	for _, line := range e.remediation() {
		fmt.Fprintf(&b, "\n  %s", line)
	}
	if d := trimDetail(e.Detail); d != "" {
		fmt.Fprintf(&b, "\n  detail: %s", d)
	}
	return b.String()
}

// remediation returns the indented "here's what to do" lines. Split out
// from Error so tests can assert on guidance independently of phrasing
// around it.
func (e *ProviderError) remediation() []string {
	var out []string
	switch e.Kind {
	case KindModelNotFound:
		if e.Provider == "ollama" {
			out = append(out, fmt.Sprintf("fix: pull it first (`ollama pull %s`), or point %s at a model you have (`ollama list`)", e.Model, e.modelVar()))
			break
		}
		if e.Provider == "bedrock" {
			// Bedrock's most common form of this failure isn't a retired
			// model at all — it's a valid model id that can't be invoked
			// on-demand because Anthropic models ship as cross-region
			// inference profiles. Lead with that.
			bare := e.Model
			for _, rp := range []string{"us.", "eu.", "apac."} {
				bare = strings.TrimPrefix(bare, rp)
			}
			out = append(out,
				fmt.Sprintf("fix: on Bedrock, Anthropic models must be addressed by cross-region inference profile — prefix the id with your partition (us./eu./apac.), e.g. us.%s", bare),
				fmt.Sprintf("then check model access is enabled for this account/region in the Bedrock console, and set %s in %s", e.modelVar(), envFileHint()))
			break
		}
		varName, fromDefault := e.modelOrigin()
		if fromDefault {
			out = append(out,
				// `shmem upgrade`, not `brew upgrade shmem`: Homebrew
				// left the release pipeline in v0.2.26 and the formula is
				// no longer maintained per release, so brew would either
				// no-op or install something stale. internal/update's own
				// upgrade notice says `shmem upgrade` — this must match it,
				// or shmem hands out two different answers to the same
				// question.
				fmt.Sprintf("fix: this is shmem's built-in default for %s, and %s no longer serves it — run `shmem upgrade`, or pin a current model with %s in %s",
					e.Provider, e.Provider, varName, envFileHint()))
		} else if def := defaultModelFor(e.Provider, e.Role); def != "" {
			out = append(out,
				fmt.Sprintf("fix: %s is set to a model %s does not serve — edit %s in %s, or unset it to use shmem's default (%s)",
					varName, e.Provider, varName, envFileHint(), def))
		} else {
			out = append(out,
				fmt.Sprintf("fix: %s is set to a model %s does not serve — edit %s in %s", varName, e.Provider, varName, envFileHint()))
		}
		if len(e.Alt) > 0 {
			out = append(out, fmt.Sprintf("%s currently serves: %s", e.Provider, strings.Join(e.Alt, ", ")))
		}
		out = append(out, fmt.Sprintf("see the full live list: `shmem admin models %s`", e.Provider))
	case KindAuth:
		switch e.Provider {
		case "vertex":
			out = append(out, "fix: sign in again with `gcloud auth application-default login`, and check that the account has the Vertex AI User role (roles/aiplatform.user) on SHMEM_VERTEX_PROJECT")
		case "bedrock":
			out = append(out, "fix: check the AWS credentials shmem uses (AWS_PROFILE; run `aws sso login` for an SSO profile), and that they may invoke the model")
		default:
			out = append(out, fmt.Sprintf("fix: check the %s API key in %s (rotated? truncated? wrong provider's key?)", e.Provider, envFileHint()))
		}
	case KindForbidden:
		switch e.Provider {
		case "bedrock":
			out = append(out, "fix: the AWS credentials work, but they may not make this call — check that their IAM policy allows bedrock:InvokeModel and that model access is enabled for this model in the Bedrock console")
		case "vertex":
			out = append(out, "fix: the signed-in account may not make this call — check that it has the Vertex AI User role (roles/aiplatform.user) on SHMEM_VERTEX_PROJECT, and see the detail below for any project setting the model needs")
		default:
			out = append(out, fmt.Sprintf("fix: the %s credential works, but the account may not make this call — the detail below says why", e.Provider))
		}
	case KindQuota:
		out = append(out, fmt.Sprintf("fix: top up the %s account, or switch providers via SHMEM_QA_PROVIDER in %s", e.Provider, envFileHint()))
	case KindEndpoint:
		if e.Endpoint != "" {
			out = append(out, fmt.Sprintf("requested: %s", e.Endpoint))
		}
		out = append(out, fmt.Sprintf("fix: check SHMEM_OPENAI_BASE_URL in %s — it must point at an OpenAI-compatible /chat/completions root", envFileHint()))
	case KindNetwork:
		if e.Provider == "ollama" {
			out = append(out, "fix: is Ollama running? Try `ollama serve`, or set SHMEM_QA_PROVIDER=mock for keyword-only mode")
		}
	}
	return out
}

// modelVar names the env var that selects this role's model, without
// claiming to know where the current value came from.
func (e *ProviderError) modelVar() string {
	switch e.Role {
	case RoleQA:
		return "SHMEM_QA_MODEL"
	case RoleRouting:
		return "SHMEM_LLM_MODEL"
	default:
		return "SHMEM_QA_MODEL"
	}
}

// modelOrigin reports which env var actually supplied the model string
// and whether it came from shmem's compiled-in default instead.
//
// This matters for the QA role specifically: SHMEM_QA_MODEL falls back
// to SHMEM_LLM_MODEL, so "set SHMEM_QA_MODEL" can send a user editing a
// variable that isn't where the stale value lives. Name the var that is
// actually feeding the dead value.
func (e *ProviderError) modelOrigin() (varName string, fromDefault bool) {
	candidates := []string{"SHMEM_QA_MODEL", "SHMEM_LLM_MODEL"}
	if e.Role == RoleRouting {
		candidates = []string{"SHMEM_LLM_MODEL"}
	}
	for _, v := range candidates {
		if os.Getenv(v) != "" {
			return v, false
		}
	}
	return candidates[0], true
}

// envFileHint is where users edit config. Kept as a helper so the
// message stays right if the location ever moves; internal/config owns
// the real path but importing it here would be a cycle.
func envFileHint() string { return config.EnvFileLabel() }

// trimDetail bounds a provider payload so a JSON error blob can't push
// the remediation lines out of a terminal scrollback.
func trimDetail(s string) string {
	s = strings.TrimSpace(s)
	s = strings.Join(strings.Fields(s), " ")
	const max = 300
	if len(s) > max {
		return s[:max] + "…"
	}
	return s
}

// modelNotFoundMarkers are the substrings providers use to say "that
// model string means nothing to me". Collected from live failures rather
// than from docs, because the wording differs per provider and per
// error-code generation:
//
//	openai      "The model `gpt-…` does not exist or you do not have access to it."
//	openai      {"code": "model_not_found"}
//	anthropic   {"type": "not_found_error", "message": "model: claude-…"}
//	gemini      "models/gemini-… is not found for API version v1beta"
//	ollama      "model 'qwen…' not found, try pulling it first"
//	bedrock     ValidationException / ResourceNotFoundException on the model id
//
// Matching is substring-on-lowercase: over-matching here costs a
// slightly-off remediation line, while under-matching costs the whole
// diagnosis, so the list leans inclusive.
var modelNotFoundMarkers = []string{
	"model_not_found",
	"not_found_error", // anthropic; the only 404 shape the SDK produces for us
	"does not exist",
	"is not found",
	"not found, try pulling",
	"unknown model",
	"no such model",
	"invalid model",
	"model not found",
	"unsupported model",
	"resourcenotfound",
	"could not be found",
	"deprecated",
	"has been retired",
	"no longer available", // gemini, for a model withdrawn from new keys
	"publisher model",     // vertex: "Publisher Model `…/claude-…` not found"
}

// credentialMarkers are the substrings that mark a 403 as a rejected
// credential rather than an account that may not make the call. Without
// one, a 403 is KindForbidden: telling the user to rotate a key or sign
// in again sends them after the wrong fix. Every provider that reaches
// classifyHTTP needs its credential wording here, Bedrock included: AWS
// answers an expired or wrong key with a 403, not a 401.
var credentialMarkers = []string{
	"api key",
	"api_key",
	"credential",
	"unauthenticated",
	"authentication",
	"invalid_grant",
	"access token",
	"security token",     // aws: "The security token included in the request is expired"
	"expiredtoken",       // aws error code
	"unrecognizedclient", // aws error code
	"signature",          // aws: "The request signature we calculated does not match…"
}

// classifyHTTP maps an HTTP status + response body to an ErrKind.
//
// Status alone is not enough: a 404 is a dead model when the body talks
// about a model and a bad base URL when it doesn't, and a 429 is a
// throttle when the account has credit and terminal when it doesn't.
func classifyHTTP(status int, body string) ErrKind {
	lower := strings.ToLower(body)
	mentionsModel := false
	for _, m := range modelNotFoundMarkers {
		if strings.Contains(lower, m) {
			mentionsModel = true
			break
		}
	}

	switch {
	case status == 401:
		return KindAuth
	case status == 403:
		// 403 splits three ways: "no access to this model" (fix the
		// model), a rejected credential (fix the credential), or an
		// account that may not make this call (fix the account or
		// project — a role, a region, a setting the model requires).
		if mentionsModel || strings.Contains(lower, "access to model") {
			return KindModelNotFound
		}
		for _, m := range credentialMarkers {
			if strings.Contains(lower, m) {
				return KindAuth
			}
		}
		return KindForbidden
	case status == 404:
		if mentionsModel {
			return KindModelNotFound
		}
		// A 404 with nothing model-shaped in it is the path, not the
		// model — the classic symptom of a base URL pointed at the
		// wrong API root.
		return KindEndpoint
	case status == 429:
		if strings.Contains(lower, "insufficient_quota") || strings.Contains(lower, "exceeded your current quota") || strings.Contains(lower, "billing") {
			return KindQuota
		}
		return KindRateLimit
	case status == 400 || status == 422:
		// Deprecated models are frequently retired *into* a 400 rather
		// than a 404, so check the model markers before giving up.
		if mentionsModel {
			return KindModelNotFound
		}
		return KindBadRequest
	case status >= 500:
		return KindServer
	case status >= 200 && status < 300:
		// Some OpenAI-compatible proxies answer 200 with an error
		// envelope; a model complaint in there is still a dead model.
		if mentionsModel {
			return KindModelNotFound
		}
		return KindUnknown
	default:
		if mentionsModel {
			return KindModelNotFound
		}
		return KindUnknown
	}
}

// httpProviderError builds a ProviderError from a raw HTTP failure and
// attaches live-model suggestions when the model itself is the problem.
//
// The suggestion lookup is a network call on an already-failing path, so
// it is strictly best-effort and bounded (see suggestAlternatives).
func httpProviderError(p providerIdentity, status int, body, endpoint string) *ProviderError {
	pe := &ProviderError{
		Provider: p.provider,
		Model:    p.model,
		Role:     p.role,
		Kind:     classifyHTTP(status, body),
		Status:   status,
		Detail:   body,
		Endpoint: endpoint,
	}
	if pe.Kind == KindModelNotFound {
		pe.Alt = suggestAlternatives(p)
	}
	return pe
}

// networkProviderError wraps a transport-level failure (no HTTP
// response at all).
func networkProviderError(p providerIdentity, err error) *ProviderError {
	return &ProviderError{
		Provider: p.provider,
		Model:    p.model,
		Role:     p.role,
		Kind:     KindNetwork,
		Detail:   err.Error(),
		Err:      err,
	}
}

// providerIdentity is the "who am I" bundle each provider hands to the
// error constructors. Grouping it keeps the call sites in the hot retry
// loops to one argument.
type providerIdentity struct {
	provider string
	model    string
	role     Role
	baseURL  string
	apiKey   string
}

// AsProviderError extracts a *ProviderError from anywhere in an error
// chain. Returns nil when there isn't one.
func AsProviderError(err error) *ProviderError {
	var pe *ProviderError
	if errors.As(err, &pe) {
		return pe
	}
	return nil
}

// IsModelNotFound reports whether err (or anything it wraps) is a dead
// or inaccessible model. This is the predicate callers use to decide
// "config problem, not an outage".
func IsModelNotFound(err error) bool {
	pe := AsProviderError(err)
	return pe != nil && pe.Kind == KindModelNotFound
}

// rankAlternatives orders live model ids by how plausibly they replace
// dead. Shared prefix length is a crude but effective proxy: a user on
// "gpt-5.3-chat-latest" wants to see the gpt-5.x line first, and someone
// on "claude-haiku-4-5-…" wants the haiku models, not opus.
//
// preferred, when it appears in live, is hoisted to the front regardless
// of similarity. That's shmem's own default for this provider and role —
// the one choice we've actually validated. Similarity alone ranks badly
// here in a way worth naming: against OpenAI's real catalog, a user on
// the retired gpt-5.3-chat-latest gets gpt-5.1 / gpt-5.2 / gpt-5.3-codex
// as "closest", which are all older or purpose-built for something else.
// The lexically-nearest live model is not the same thing as the right
// replacement, and pretending otherwise would send users sideways rather
// than forward.
func rankAlternatives(dead string, live []string, limit int, preferred string) []string {
	type scored struct {
		name string
		pfx  int
	}
	ranked := make([]scored, 0, len(live))
	for _, m := range live {
		if preferred != "" && m == preferred {
			continue // hoisted below
		}
		ranked = append(ranked, scored{name: m, pfx: commonPrefixLen(strings.ToLower(dead), strings.ToLower(m))})
	}
	sort.SliceStable(ranked, func(i, j int) bool {
		if ranked[i].pfx != ranked[j].pfx {
			return ranked[i].pfx > ranked[j].pfx
		}
		// Tie-break toward shorter names: providers publish both
		// "gpt-5.6-luna" and "gpt-5.6-luna-2026-04-11", and the
		// unpinned alias is the better default suggestion.
		if len(ranked[i].name) != len(ranked[j].name) {
			return len(ranked[i].name) < len(ranked[j].name)
		}
		return ranked[i].name < ranked[j].name
	})
	out := make([]string, 0, len(ranked)+1)
	if preferred != "" && containsString(live, preferred) {
		out = append(out, preferred)
	}
	for _, r := range ranked {
		out = append(out, r.name)
	}
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}

func commonPrefixLen(a, b string) int {
	n := min(len(a), len(b))
	for i := range n {
		if a[i] != b[i] {
			return i
		}
	}
	return n
}
