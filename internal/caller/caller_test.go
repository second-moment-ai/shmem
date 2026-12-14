package caller

import "testing"

func env(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestResolve(t *testing.T) {
	cases := []struct {
		name   string
		flag   string
		env    map[string]string
		want   string
		source Source
	}{
		{"flag wins", "hook-agent", map[string]string{"SHMEM_CALLER_AGENT": "x", "CLAUDECODE": "1"}, "hook-agent", FromFlag},
		{"explicit env beats detection", "", map[string]string{"SHMEM_CALLER_AGENT": "my-agent", "CLAUDECODE": "1"}, "my-agent", FromEnv},
		{"claude code by CLAUDECODE", "", map[string]string{"CLAUDECODE": "1"}, ClaudeCode, FromDetected},
		{"claude code by AI_AGENT", "", map[string]string{"AI_AGENT": "claude-code_2-1-280_agent"}, ClaudeCode, FromDetected},
		{"codex by thread id", "", map[string]string{"CODEX_THREAD_ID": "t"}, Codex, FromDetected},
		{"codex by session id", "", map[string]string{"CODEX_SESSION_ID": "s"}, Codex, FromDetected},
		{"codex inside claude code is codex", "", map[string]string{"CLAUDECODE": "1", "AI_AGENT": "claude-code_x", "CODEX_THREAD_ID": "t"}, Codex, FromDetected},
		{"gemini cli", "", map[string]string{"GEMINI_CLI": "1"}, Gemini, FromDetected},
		{"gemini inside claude code is gemini", "", map[string]string{"CLAUDECODE": "1", "GEMINI_CLI": "1"}, Gemini, FromDetected},
		{"pi", "", map[string]string{"PI_CODING_AGENT": "true"}, Pi, FromDetected},
		{"pi inside claude code is pi", "", map[string]string{"CLAUDECODE": "1", "AI_AGENT": "claude-code_x", "PI_CODING_AGENT": "true"}, Pi, FromDetected},
		{"grok by GROK_AGENT", "", map[string]string{"GROK_AGENT": "1"}, Grok, FromDetected},
		{"grok inside claude code is grok", "", map[string]string{"CLAUDECODE": "1", "GROK_AGENT": "1"}, Grok, FromDetected},
		{"codex inside grok is codex", "", map[string]string{"GROK_AGENT": "1", "CODEX_THREAD_ID": "t"}, Codex, FromDetected},
		{"grok hook", "", map[string]string{"GROK_HOOK_EVENT": "stop", "CLAUDECODE": "1"}, Grok, FromDetected},
		{"GROK_AGENT naming an agent definition isn't grok", "", map[string]string{"GROK_AGENT": "reviewer"}, CLI, FromDefault},
		{"GEMINI_CLI other than 1 isn't gemini", "", map[string]string{"GEMINI_CLI": "true"}, CLI, FromDefault},
		{"CLAUDECODE other than 1 isn't claude code", "", map[string]string{"CLAUDECODE": "0"}, CLI, FromDefault},
		{"unrelated AI_AGENT isn't claude code", "", map[string]string{"AI_AGENT": "other-agent"}, CLI, FromDefault},
		{"terminal", "", map[string]string{}, CLI, FromDefault},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, src := Resolve(c.flag, env(c.env))
			if got != c.want || src != c.source {
				t.Fatalf("Resolve = (%q, %q), want (%q, %q)", got, src, c.want, c.source)
			}
		})
	}
}

func TestResolveHook(t *testing.T) {
	// Under a Grok hook, Grok's marker wins over the flag and the env label.
	got, src := ResolveHook("claude-code", env(map[string]string{"GROK_HOOK_EVENT": "post_tool_use", "SHMEM_CALLER_AGENT": "x"}))
	if got != Grok || src != FromDetected {
		t.Fatalf("ResolveHook under Grok = (%q, %q), want (%q, %q)", got, src, Grok, FromDetected)
	}
	// Anywhere else it is Resolve.
	got, src = ResolveHook("claude-code", env(map[string]string{"GROK_AGENT": "1"}))
	if got != "claude-code" || src != FromFlag {
		t.Fatalf("ResolveHook outside a Grok hook = (%q, %q), want the flag", got, src)
	}
}
