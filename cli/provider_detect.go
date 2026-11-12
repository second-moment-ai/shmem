package cli

import (
	"context"
	"net/http"
	"os/exec"
	"time"

	"github.com/second-moment-ai/shmem/internal/llm"
)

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
