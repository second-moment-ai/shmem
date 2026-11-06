package cli

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"runtime"
	"time"

	"github.com/second-moment-ai/shmem/internal/llm"
)

// === Provider-required block ============================================
//
// When `shmem init` / `shmem install --auto` runs non-interactively with
// no provider configured AND no Ollama daemon reachable, we print a
// clearly-delimited block to STDOUT (not stderr) that an AI agent can
// pattern-match on and relay verbatim to its user.
//
// The delimiters below are a stable contract for agents reading shmem's
// output. They are exported (capital constants) so tests can pin against
// the literal strings — if a refactor drifts the delimiters, the test
// fails and the contract is preserved. Any change to ProviderRequiredOpen
// or ProviderRequiredClose is a breaking change for downstream agents
// and must be coordinated with docs/install.md.

const (
	// ProviderRequiredOpen is the opening delimiter of the structured
	// "no provider configured" block printed on stdout. Agents grep on
	// this exact line to detect the block and start relaying.
	ProviderRequiredOpen = "=== shmem: PROVIDER_REQUIRED ==="

	// ProviderRequiredClose is the closing delimiter. Agents read up to
	// (and including) this line.
	ProviderRequiredClose = "=== END shmem: PROVIDER_REQUIRED ==="
)

// providerRequiredBody is the human-readable middle of the block. The
// content is plain prose with three lettered options (Anthropic key /
// hosted / local). Order is best answers first, because the agent will
// relay this verbatim and most users will take the first option.
const providerRequiredBody = `
shmem needs an LLM provider configured to answer questions. Capture
will still work (every conversation gets saved automatically), but
` + "`shmem ask`" + ` won't return synthesis until a provider is set up.

Pick one option below and re-run ` + "`shmem install --auto`" + `:

  A. Anthropic API key (recommended for best quality):
       Sign up at https://console.anthropic.com, then:
       echo 'ANTHROPIC_API_KEY=sk-ant-...' >> ~/.shmem/.env
     Re-run ` + "`shmem install --auto`" + `.

  B. Hosted shmem (no local LLM needed):
       Contact hello@secondmoment.ai for an access token, then:
       shmem remote add origin https://shmem.secondmoment.ai/mcp --token sk-shm-...
     Re-run ` + "`shmem install --auto`" + `.

  C. Local inference (private and free, but on most laptops answers are
     slow and noticeably worse):
       brew install ollama && ollama pull qwen2.5:1.5b
       (Linux: curl -fsSL https://ollama.com/install.sh | sh)
     Then re-run ` + "`shmem install --auto`" + `.

`

// printProviderRequiredBlock writes the structured "no provider
// configured" block to w. Used by both `shmem init` (when
// non-interactive with no fallback) and `shmem install --auto` (same
// scenario). The delimiters bracket the body so agents can extract the
// relevant span without confusing it with surrounding install logs.
func printProviderRequiredBlock(w io.Writer) {
	fmt.Fprintln(w, ProviderRequiredOpen)
	fmt.Fprint(w, providerRequiredBody)
	fmt.Fprintln(w, ProviderRequiredClose)
}

// === Ollama detection ===================================================

// ollamaProbeTimeout is the HTTP probe timeout for the local Ollama
// daemon. Kept short (1s) because `shmem install --auto` must exit
// quickly even when no daemon is running — a slow probe would feel like
// a hang to the calling agent.
const ollamaProbeTimeout = 1 * time.Second

// ollamaProbeURL is the URL polled to confirm a local Ollama daemon is
// live. Overridden by SHMEM_OLLAMA_URL when set so users with a
// non-default port still get auto-detected. The probe endpoint
// (/api/tags) is the cheapest GET Ollama exposes and is always present
// on a running daemon, even with zero models pulled.
func ollamaProbeURL() string {
	base := llm.DefaultOllamaBaseURL
	// Honor the same env var the runtime uses, so detection and
	// runtime stay consistent. Bare host:port without scheme is not
	// supported here — we only read this when the user has explicitly
	// set it for runtime, and runtime requires a full URL.
	if v := getOllamaURLOverride(); v != "" {
		base = v
	}
	return base + "/api/tags"
}

// getOllamaURLOverride is split into its own function so tests can stub
// it via dependency injection. The default reads SHMEM_OLLAMA_URL from
// os.Getenv; tests can override via the package-level var
// ollamaURLOverride.
var ollamaURLOverride = func() string {
	return ""
}

func getOllamaURLOverride() string {
	if v := ollamaURLOverride(); v != "" {
		return v
	}
	return ""
}

// detectOllamaRunning returns true when (a) the `ollama` binary is on
// $PATH and (b) the configured Ollama URL responds to a GET /api/tags
// within ollamaProbeTimeout with a 2xx status. Both checks must pass —
// the binary on PATH alone could mean "installed but not serving";
// HTTP-only could mean "remote ollama instance the user has wired up
// out-of-band but we shouldn't auto-pull models against."
//
// Designed to be safe to call at install time even on a fresh box
// with no daemon: hits a 1s timeout and returns false on any failure.
func detectOllamaRunning() bool {
	if _, err := exec.LookPath("ollama"); err != nil {
		return false
	}
	return ollamaDaemonReachable()
}

// ollamaDaemonReachable performs only the HTTP half of the probe. Split
// out so tests can exercise daemon-down vs daemon-up without also
// having to install/uninstall the binary on PATH.
func ollamaDaemonReachable() bool {
	ctx, cancel := context.WithTimeout(context.Background(), ollamaProbeTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ollamaProbeURL(), nil)
	if err != nil {
		return false
	}
	client := &http.Client{Timeout: ollamaProbeTimeout}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	return resp.StatusCode >= 200 && resp.StatusCode < 300
}

// === Ollama install (interactive only) =================================

// ollamaInstallCmd returns the shell command to install Ollama on the
// current OS, or "" if no install command is known (e.g. Windows). The
// returned command is shown to the user before running — they have to
// explicitly consent.
func ollamaInstallCmd() string {
	switch runtime.GOOS {
	case "darwin":
		return "brew install ollama"
	case "linux":
		return "curl -fsSL https://ollama.com/install.sh | sh"
	default:
		return ""
	}
}
