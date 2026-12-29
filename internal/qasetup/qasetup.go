// Package qasetup finds an LLM to answer questions with and records it in
// the env file. `shmem install` runs it up front; `shmem ask` and the MCP
// ask_memory tool run it when nothing is configured, so an LLM set up
// after install (a key, Ollama, a Claude Code sign-in) is picked up
// without running install again.
package qasetup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/second-moment-ai/shmem/internal/config"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/login"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/remotedb"
	"github.com/second-moment-ai/shmem/internal/remotes"
)

// Answerer is what answers a question asked on this machine.
type Answerer int

const (
	Nobody  Answerer = iota
	Local            // an LLM this machine reaches itself
	Account          // the server this machine is signed in to
)

// DetectedVar records in the env file which provider Save wrote there, so a
// provider shmem found isn't mistaken for one the person chose. One edited
// since no longer matches it.
const DetectedVar = "SHMEM_QA_PROVIDER_DETECTED"

// setBeforeEnvFile is a variable so tests can stand in for the shell.
var setBeforeEnvFile = config.SetBeforeEnvFile

// Who says what answers a question asked on this machine:
//
//  1. an LLM the person chose (Chosen);
//  2. the server they are signed in to, when it answers for its accounts;
//  3. an LLM found on the machine: an API key, or a provider Save wrote;
//  4. any other server they are signed in to.
//
// Nobody means callers should Adopt a provider or say how to set one up.
func Who() Answerer {
	if Chosen() != "" {
		return Local
	}
	if _, ok := remotedb.AnsweringRemote(); ok {
		return Account
	}
	if LocalReady() {
		return Local
	}
	if remotedb.HasDefaultRemote() {
		return Account
	}
	if llm.QAProviderAvailable() {
		return Local // set up, but its key isn't here: MissingKey says so
	}
	return Nobody
}

// WhoFor is Who for a question about project, "" for none. The server
// doesn't hold a local-only project's memory, so an LLM on this machine
// answers about one when there is one, whoever answers the rest.
func WhoFor(project string) Answerer {
	who := Who()
	if who == Account && project != "" && LocalReady() && projects.IsLocalOnly(project) {
		return Local
	}
	return who
}

// LocalReady reports whether an LLM is set up on this machine and, when it
// needs an API key, this process has it. Some agents start MCP servers
// without the keys in their own environment.
func LocalReady() bool { return llm.QAProviderAvailable() && missingKey() == "" }

// missingKey names the API key the configured provider needs and this
// process doesn't have, or "".
func missingKey() string {
	p, _ := llm.FirstEnv(llm.QAProviderChain...)
	if v := KeyVar(p); v != "" && !llm.HasCredential(p) {
		return v
	}
	return ""
}

// MissingKey explains a provider that is configured without its API key, or
// returns nil when that isn't what is wrong.
func MissingKey() error {
	v := missingKey()
	if v == "" {
		return nil
	}
	p, _ := llm.FirstEnv(llm.QAProviderChain...)
	msg := fmt.Sprintf("shmem is set to answer through %s, but %s isn't set here. Add it to %s", Label(p), v, config.EnvFilePath())
	if remotedb.HasDefaultRemote() {
		msg += ", or have your shmem account answer: shmem install --provider account"
	}
	return errors.New(msg)
}

// AccountHost names the server this machine is signed in to, as in
// "shmem.example.com", or "" when there is none.
func AccountHost() string {
	store, err := remotes.Load()
	if err != nil {
		return ""
	}
	rem, ok := store.DefaultRemote()
	if !ok || rem.URL == "" {
		return ""
	}
	return login.HostOf(rem.URL)
}

// AskAccount has the server this machine is signed in to answer question.
// ok is false when there is none.
func AskAccount(ctx context.Context, question string, opts remotedb.AskOptions) (answer remotedb.AskResult, ok bool, err error) {
	if opts.Near != "" && projects.IsLocalOnly(opts.Near) {
		opts.Near = "" // the server holds nothing of it, and needn't learn its name
	}
	answer, ok, err = remotedb.AskDefaultRemote(ctx, question, opts)
	if err == nil || !ok {
		return answer, ok, err
	}
	host := AccountHost()
	var signedOut *remotes.SignedOutError
	switch {
	case errors.As(err, &signedOut):
		return answer, true, signedOut
	case errors.Is(err, remotedb.ErrUnauthorized):
		return answer, true, fmt.Errorf("%s no longer accepts this machine's sign-in: run `shmem login` to sign in again", host)
	}
	return answer, true, fmt.Errorf("%s couldn't answer: %w\nYour memory is still on this machine: `shmem query` searches it. To answer with an LLM of your own instead: shmem install --provider anthropic (or openai, gemini, ollama)", host, err)
}

// UnsearchedNote says that memory kept on this machine alone wasn't part of
// an answer the account gave, or "" when there is nothing to say: about
// project when it is local-only, and about any others when the answer found
// nothing.
func UnsearchedNote(project string, foundNothing bool) string {
	if project != "" && projects.IsLocalOnly(project) {
		return fmt.Sprintf("Memory in %s stays on this machine, so your account couldn't search it. `shmem query` can. To sync it: shmem admin project sync %s", projects.DisplayName(project), projects.DisplayName(project))
	}
	if n := len(projects.LocalOnlyProjects()); foundNothing && n > 0 {
		return fmt.Sprintf("%s on this machine %s synced to your account, so %s searched. `shmem query` searches everything here; `shmem admin project list` shows which.", count(n, "project"), pick(n, "isn't", "aren't"), pick(n, "it wasn't", "they weren't"))
	}
	return ""
}

func count(n int, noun string) string { return fmt.Sprintf("%d %s", n, pick(n, noun, noun+"s")) }

func pick(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// Chosen returns the provider the person set for answering questions, or ""
// when there is none or shmem set it itself. A provider an older shmem found
// counts as chosen: nothing recorded which it was.
//
// The mark is about the env file's provider. The same one set in the shell,
// or in an agent's MCP config, is the person's choice.
func Chosen() string {
	p, name := llm.FirstEnv(llm.QAProviderChain...)
	if p == os.Getenv(DetectedVar) && (setBeforeEnvFile(DetectedVar) || !setBeforeEnvFile(name)) {
		return ""
	}
	return p
}

// ErrNotSignedIn means UseAccount found no server to answer.
var ErrNotSignedIn = errors.New("this machine isn't signed in to a shmem account")

// UseAccount has the server this machine is signed in to answer its
// questions, dropping any provider and model set in the env file. API keys
// stay. inShell names a provider variable that still overrides it, set
// outside the file.
func UseAccount() (rem remotes.Remote, inShell string, err error) {
	store, err := remotes.Load()
	if err != nil {
		return remotes.Remote{}, "", err
	}
	rem, ok := store.DefaultRemote()
	if !ok || rem.URL == "" || rem.Token == "" {
		return remotes.Remote{}, "", ErrNotSignedIn
	}
	if err := remotes.ChooseAnswers(rem.Name); err != nil {
		return rem, "", err
	}
	removed, err := config.UnsetEnvFileValues(slices.Concat([]string{DetectedVar}, llm.QAProviderChain, llm.QAModelChain)...)
	if err != nil {
		return rem, "", err
	}
	for k, v := range removed {
		if os.Getenv(k) == v && !setBeforeEnvFile(k) { // the file's, not the shell's
			_ = os.Unsetenv(k)
		}
	}
	if p, name := llm.FirstEnv(llm.QAProviderChain...); p != "" {
		inShell = name
	}
	return rem, inShell, nil
}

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
			"SHMEM_QA_MODEL":       llm.VertexClaudeModel,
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
	if _, err := config.UnsetEnvFileValues(DetectedVar); err != nil {
		return err
	}
	_ = os.Unsetenv(DetectedVar)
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
	if err := config.SetEnvFileValue(DetectedVar, c.Provider); err != nil {
		return err
	}
	set := map[string]string{"SHMEM_QA_PROVIDER": c.Provider, DetectedVar: c.Provider}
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
