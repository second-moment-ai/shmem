package cli

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/sync"
)

// recordSpawns replaces the detached-pull spawner with a counter.
func recordSpawns(t *testing.T) *atomic.Int32 {
	t.Helper()
	var n atomic.Int32
	orig := spawnBackgroundPull
	spawnBackgroundPull = func() error { n.Add(1); return nil }
	t.Cleanup(func() { spawnBackgroundPull = orig })
	return &n
}

// The prompt hook never waits on the network for the sweep: against a
// remote that never answers, deciding and spawning is immediate.
func TestMaybeSpawnSweep_DoesNotBlockOnRemote(t *testing.T) {
	hang := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-hang }))
	t.Cleanup(func() { close(hang); srv.Close() })
	configureRemote(t, srv.URL)
	spawns := recordSpawns(t)

	start := time.Now()
	maybeSpawnSweep()
	if d := time.Since(start); d > 500*time.Millisecond {
		t.Errorf("maybeSpawnSweep took %s against an unresponsive remote", d)
	}
	if spawns.Load() != 1 {
		t.Errorf("spawns = %d, want 1", spawns.Load())
	}
}

// One spawn per sweep interval, whatever the prompt rate; none when no
// remote is configured or a sweep just ran.
func TestMaybeSpawnSweep_Debounced(t *testing.T) {
	t.Setenv("SHMEM_SWEEP_INTERVAL", "1h")
	t.Setenv("SHMEM_ROOT", t.TempDir())
	spawns := recordSpawns(t)
	maybeSpawnSweep()
	if spawns.Load() != 0 {
		t.Fatalf("spawned with no remote configured")
	}

	const url = "http://127.0.0.1:1"
	configureRemote(t, url)
	for range 5 {
		maybeSpawnSweep()
	}
	if spawns.Load() != 1 {
		t.Errorf("five prompts spawned %d pulls, want 1", spawns.Load())
	}

	// A fresh root whose last sweep just completed: not due.
	configureRemote(t, url)
	dir, err := hostedDir(".sync")
	if err != nil {
		t.Fatal(err)
	}
	st, err := sync.LoadState(dir, url)
	if err != nil {
		t.Fatal(err)
	}
	st.LastSharedSweep = time.Now()
	if err := st.Save(); err != nil {
		t.Fatal(err)
	}
	maybeSpawnSweep()
	if spawns.Load() != 1 {
		t.Errorf("spawned although a sweep just ran (spawns=%d)", spawns.Load())
	}
}

// The user-message hook is what triggers it.
func TestHookUserMessage_SpawnsBackgroundSweep(t *testing.T) {
	configureRemote(t, "http://127.0.0.1:1")
	t.Setenv("SHMEM_DB_PATH", "")
	t.Setenv("SHMEM_TREE_PATH", "")
	t.Setenv(hookDedupDisableEnv, "off")
	spawns := recordSpawns(t)

	restore := withStdin(t, `{"prompt":"what did we decide about the burst clamp?","session_id":"s1","cwd":"`+t.TempDir()+`"}`)
	defer restore()
	cmd := newHookUserMessageCmd()
	cmd.SetArgs(nil)
	if err := cmd.Execute(); err != nil {
		t.Fatalf("hook user-message: %v", err)
	}
	if spawns.Load() != 1 {
		t.Errorf("user-message hook spawned %d background pulls, want 1", spawns.Load())
	}
}

// A spawn that fails is not recorded: the next prompt tries again
// rather than going quiet for a sweep interval.
func TestMaybeSpawnSweep_FailedSpawnRetriesNextPrompt(t *testing.T) {
	t.Setenv("SHMEM_SWEEP_INTERVAL", "1h")
	configureRemote(t, "http://127.0.0.1:1")
	var attempts atomic.Int32
	orig := spawnBackgroundPull
	spawnBackgroundPull = func() error {
		if attempts.Add(1) == 1 {
			return errors.New("exec: no such file")
		}
		return nil
	}
	t.Cleanup(func() { spawnBackgroundPull = orig })

	maybeSpawnSweep() // fails
	maybeSpawnSweep() // retried, succeeds
	maybeSpawnSweep() // debounced
	if n := attempts.Load(); n != 2 {
		t.Errorf("spawn attempts = %d, want 2 (failed one retried, then debounced)", n)
	}
}

// A prompt too short to save still hands the agent what shmem has to tell
// it: the floor is about what is worth keeping, not what the agent hears.
func TestHookUserMessage_ShortPromptStillGetsContext(t *testing.T) {
	root := t.TempDir()
	t.Setenv("SHMEM_ROOT", root)
	t.Setenv("SHMEM_DB_PATH", "")
	t.Setenv("SHMEM_TREE_PATH", "")
	t.Setenv(hookDedupDisableEnv, "off")
	recordSpawns(t)
	// A default remote whose session has no refresh token reads as signed out.
	remotesJSON := `{"version": 1, "default": "r", "remotes": {"r": {"url": "http://127.0.0.1:1", "token": "",
  "added_at": "2026-01-01T00:00:00Z", "session": {"token_url": "http://127.0.0.1:1/token",
  "client_id": "c", "resource": "http://127.0.0.1:1", "expiry": "2026-01-01T00:00:00Z"}}}}`
	if err := os.WriteFile(filepath.Join(root, "remotes.json"), []byte(remotesJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	restore := withStdin(t, `{"prompt":"ok go","session_id":"s1","cwd":"`+t.TempDir()+`"}`)
	defer restore()
	out := captureStdout(t, func() {
		cmd := newHookUserMessageCmd()
		cmd.SetArgs(nil)
		if err := cmd.Execute(); err != nil {
			t.Fatalf("hook user-message: %v", err)
		}
	})
	if !strings.Contains(out, "shmem is signed out of 127.0.0.1:1") {
		t.Errorf("short prompt got no signed-out reminder; stdout = %q", out)
	}
}

// Grok Build discards what an allowing prompt hook prints, so a hook run
// by Grok leaves the reminder for an agent that will show it.
func TestHookUserMessage_GrokLeavesContextForOtherAgents(t *testing.T) {
	root := t.TempDir()
	t.Setenv("SHMEM_ROOT", root)
	t.Setenv("SHMEM_DB_PATH", "")
	t.Setenv("SHMEM_TREE_PATH", "")
	t.Setenv(hookDedupDisableEnv, "off")
	recordSpawns(t)
	remotesJSON := `{"version": 1, "default": "r", "remotes": {"r": {"url": "http://127.0.0.1:1", "token": "",
  "added_at": "2026-01-01T00:00:00Z", "session": {"token_url": "http://127.0.0.1:1/token",
  "client_id": "c", "resource": "http://127.0.0.1:1", "expiry": "2026-01-01T00:00:00Z"}}}}`
	if err := os.WriteFile(filepath.Join(root, "remotes.json"), []byte(remotesJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	cwd := t.TempDir()
	run := func() string {
		restore := withStdin(t, `{"prompt":"ok go","session_id":"s1","cwd":"`+cwd+`"}`)
		defer restore()
		return captureStdout(t, func() {
			cmd := newHookUserMessageCmd()
			cmd.SetArgs(nil)
			if err := cmd.Execute(); err != nil {
				t.Fatalf("hook user-message: %v", err)
			}
		})
	}

	t.Setenv("GROK_HOOK_EVENT", "user_prompt_submit")
	if out := run(); strings.Contains(out, "signed out") {
		t.Errorf("a hook run by Grok printed the reminder Grok would discard; stdout = %q", out)
	}
	t.Setenv("GROK_HOOK_EVENT", "")
	if out := run(); !strings.Contains(out, "shmem is signed out of 127.0.0.1:1") {
		t.Errorf("the reminder was spent on the Grok run; stdout = %q", out)
	}
}

// Grok Build reads a hook's additionalContext only after a tool call, so
// the tool-use hook delivers there what the prompt hook left alone: as a
// PostToolUse output, once, in the main session only, and only under Grok.
func TestHookToolUse_GrokDeliversContext(t *testing.T) {
	root := t.TempDir()
	t.Setenv("SHMEM_ROOT", root)
	t.Setenv("SHMEM_DB_PATH", "")
	t.Setenv("SHMEM_TREE_PATH", "")
	t.Setenv(hookDedupDisableEnv, "off")
	recordSpawns(t)
	remotesJSON := `{"version": 1, "default": "r", "remotes": {"r": {"url": "http://127.0.0.1:1", "token": "",
  "added_at": "2026-01-01T00:00:00Z", "session": {"token_url": "http://127.0.0.1:1/token",
  "client_id": "c", "resource": "http://127.0.0.1:1", "expiry": "2026-01-01T00:00:00Z"}}}}`
	if err := os.WriteFile(filepath.Join(root, "remotes.json"), []byte(remotesJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	cwd := t.TempDir()
	run := func(id, extra string) string {
		restore := withStdin(t, `{"tool_name":"run_terminal_command","tool_use_id":"`+id+`","session_id":"s1","cwd":"`+cwd+`",`+extra+
			`"tool_input":{"command":"ls -la /tmp","description":"list"},"tool_response":{"type":"Bash","output_for_prompt":"total 0 files here"}}`)
		defer restore()
		return captureStdout(t, func() {
			cmd := newHookToolUseCmd()
			cmd.SetArgs(nil)
			if err := cmd.Execute(); err != nil {
				t.Fatalf("hook tool-use: %v", err)
			}
		})
	}

	const reminder = "shmem is signed out of 127.0.0.1:1"
	if out := run("t0", ""); strings.Contains(out, reminder) {
		t.Errorf("the tool-use hook printed the reminder outside Grok; stdout = %q", out)
	}
	t.Setenv("GROK_HOOK_EVENT", "post_tool_use")
	if out := run("t1", `"subagentType":"general",`); strings.Contains(out, reminder) {
		t.Errorf("the reminder went to a subagent's session; stdout = %q", out)
	}
	out := run("t2", "")
	var got struct {
		HookSpecificOutput struct {
			HookEventName     string `json:"hookEventName"`
			AdditionalContext string `json:"additionalContext"`
		} `json:"hookSpecificOutput"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("stdout is not one JSON object: %v; stdout = %q", err, out)
	}
	if got.HookSpecificOutput.HookEventName != "PostToolUse" || !strings.Contains(got.HookSpecificOutput.AdditionalContext, reminder) {
		t.Errorf("hook output = %+v, want a PostToolUse additionalContext carrying the reminder", got.HookSpecificOutput)
	}
	if out := run("t3", ""); out != "" {
		t.Errorf("the reminder was delivered twice; stdout = %q", out)
	}
}
