// Package qasetup finds an LLM to answer questions with and records it in
// the env file. `shmem install` runs it up front; `shmem ask` and the MCP
// ask_memory tool run it when nothing is configured, so an LLM set up
// after install (a key, Ollama, a Claude Code sign-in) is picked up
// without running install again.
package qasetup

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/second-moment-ai/shmem/internal/config"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/remotedb"
)

// Choice is a detected provider.
type Choice struct {
	Provider string
	Via      string            // how it was found, for the line that reports it
	Env      map[string]string // extra settings to record alongside it
}

// KeysProvider returns the provider implied by which API keys are set,
// or "" if none.
func KeysProvider() string {
	switch {
	case os.Getenv("SHMEM_ANTHROPIC_KEY") != "" || os.Getenv("ANTHROPIC_API_KEY") != "":
		return "anthropic"
	case os.Getenv("SHMEM_OPENAI_API_KEY") != "" || os.Getenv("OPENAI_API_KEY") != "":
		return "openai"
	case os.Getenv("SHMEM_GEMINI_API_KEY") != "" || os.Getenv("GEMINI_API_KEY") != "":
		return "gemini"
	case os.Getenv("SHMEM_OPENROUTER_API_KEY") != "" || os.Getenv("OPENROUTER_API_KEY") != "":
		return "openrouter"
	}
	return ""
}

// Detect walks the provider chain documented on `shmem install`, most
// deliberate signal first. Explicit keys beat everything. A signed-in
// agent CLI comes next: it spends the user's plan and takes a few seconds
// per answer, but answers well. Ollama is last, and only when this machine
// has no remote to answer through, because the models a laptop can run
// answer slowly and noticeably worse. The zero Choice means nothing was
// found.
func Detect() Choice {
	if p := KeysProvider(); p != "" {
		return Choice{Provider: p, Via: fmt.Sprintf("%s (%s)", Label(p), KeyVar(p))}
	}

	// Claude Code configured for a cloud provider is a strong, specific
	// signal: the user already has working Claude access there.
	cc := claudeSettingsEnv()
	if claudeEnv(cc, "CLAUDE_CODE_USE_BEDROCK") == "1" {
		env := map[string]string{}
		if r := claudeEnv(cc, "AWS_REGION", "AWS_DEFAULT_REGION"); r != "" {
			env["SHMEM_AWS_REGION"] = r
		}
		if p := cc["AWS_PROFILE"]; p != "" && os.Getenv("AWS_PROFILE") == "" {
			env["AWS_PROFILE"] = p
		}
		return Choice{Provider: "bedrock", Via: "Claude on Bedrock (from Claude Code's settings)", Env: env}
	}
	if claudeEnv(cc, "CLAUDE_CODE_USE_VERTEX") == "1" && claudeEnv(cc, "ANTHROPIC_VERTEX_PROJECT_ID") != "" {
		env := map[string]string{
			"SHMEM_VERTEX_PROJECT": claudeEnv(cc, "ANTHROPIC_VERTEX_PROJECT_ID"),
			"SHMEM_QA_MODEL":       "claude-haiku-4-5@20251001",
		}
		if r := claudeEnv(cc, "CLOUD_ML_REGION"); r != "" {
			env["SHMEM_VERTEX_LOCATION"] = r
		}
		return Choice{Provider: "vertex", Via: "Claude on Vertex AI (from Claude Code's settings)", Env: env}
	}

	for _, p := range []string{llm.ProviderClaudeCLI, llm.ProviderCodexCLI} {
		if llm.AgentCLISignedIn(p) {
			return Choice{Provider: p, Via: fmt.Sprintf("your %s sign-in (%s)", llm.AgentCLILabel(p), AgentCLICommand(p))}
		}
	}

	if remotedb.HasDefaultRemote() {
		return Choice{}
	}
	if models, err := llm.OllamaModels(time.Second); err == nil {
		if m := llm.PickOllamaModel(models); m != "" {
			return Choice{Provider: "ollama", Via: fmt.Sprintf("Ollama (%s)", m), Env: map[string]string{"SHMEM_QA_MODEL": m}}
		}
	}
	return Choice{}
}

// claudeSettingsEnv returns the env block of Claude Code's user settings.
// Bedrock and Vertex setups usually live there rather than in the shell,
// and Claude Code exports the block only to its own child processes, so
// an install run from a plain terminal would otherwise miss them.
func claudeSettingsEnv() map[string]string {
	dir := os.Getenv("CLAUDE_CONFIG_DIR")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil
		}
		dir = filepath.Join(home, ".claude")
	}
	data, err := os.ReadFile(filepath.Join(dir, "settings.json"))
	if err != nil {
		return nil
	}
	var s struct {
		Env map[string]any `json:"env"`
	}
	if json.Unmarshal(data, &s) != nil {
		return nil
	}
	out := make(map[string]string, len(s.Env))
	for k, v := range s.Env {
		out[k] = fmt.Sprint(v)
	}
	return out
}

// claudeEnv returns the first of names set in the process environment or,
// failing that, in Claude Code's settings env block.
func claudeEnv(settings map[string]string, names ...string) string {
	for _, n := range names {
		if v := os.Getenv(n); v != "" {
			return v
		}
		if v := settings[n]; v != "" {
			return v
		}
	}
	return ""
}

// KeyVar names the API-key variable a key-based provider reads, or "".
func KeyVar(provider string) string {
	return map[string]string{
		"anthropic":  "ANTHROPIC_API_KEY",
		"openai":     "OPENAI_API_KEY",
		"gemini":     "GEMINI_API_KEY",
		"openrouter": "OPENROUTER_API_KEY",
	}[provider]
}

// WriteProvider records provider in the env file as the QA provider, and
// as the routing provider too unless one is already set, so the choice is
// explicit and user-editable.
func WriteProvider(provider string) error {
	if err := config.SetEnvFileValue("SHMEM_QA_PROVIDER", provider); err != nil {
		return err
	}
	if os.Getenv("SHMEM_LLM_PROVIDER") != "" {
		return nil
	}
	return config.SetEnvFileValue("SHMEM_LLM_PROVIDER", provider)
}

// Save records c in the env file and sets the same values in this
// process, so the caller can use it right away.
func Save(c Choice) error {
	routingUnset := os.Getenv("SHMEM_LLM_PROVIDER") == ""
	if err := WriteProvider(c.Provider); err != nil {
		return err
	}
	set := map[string]string{"SHMEM_QA_PROVIDER": c.Provider}
	if routingUnset {
		set["SHMEM_LLM_PROVIDER"] = c.Provider
	}
	for k, v := range c.Env {
		if err := config.SetEnvFileValue(k, v); err != nil {
			return fmt.Errorf("save %s: %w", k, err)
		}
		set[k] = v
	}
	for k, v := range set {
		if err := os.Setenv(k, v); err != nil {
			return err
		}
	}
	return nil
}

// Adopt detects a provider and saves it. It reports false when nothing
// was found or it couldn't be saved.
func Adopt() (Choice, bool) {
	c := Detect()
	if c.Provider == "" {
		return Choice{}, false
	}
	if err := Save(c); err != nil {
		return Choice{}, false
	}
	return c, true
}

// Label names a provider for people.
func Label(p string) string {
	switch p {
	case "anthropic":
		return "Anthropic"
	case "openai":
		return "OpenAI"
	case "gemini":
		return "Gemini"
	case "openrouter":
		return "OpenRouter"
	case "ollama":
		return "Ollama"
	case "bedrock":
		return "Bedrock"
	case "vertex":
		return "Vertex AI"
	case llm.ProviderClaudeCLI, llm.ProviderCodexCLI:
		return llm.AgentCLILabel(p) + " (" + AgentCLICommand(p) + ")"
	}
	return p
}

// AgentCLICommand is the headless command an agent-CLI provider runs.
func AgentCLICommand(provider string) string {
	if provider == llm.ProviderCodexCLI {
		return "codex exec"
	}
	return "claude -p"
}
