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
		{"antigravity", "", map[string]string{"ANTIGRAVITY_AGENT": "1"}, Antigravity, FromDetected},
		{"antigravity by conversation id", "", map[string]string{"ANTIGRAVITY_CONVERSATION_ID": "c"}, Antigravity, FromDetected},
		{"antigravity inside claude code is antigravity", "", map[string]string{"CLAUDECODE": "1", "AI_AGENT": "claude-code_x", "ANTIGRAVITY_AGENT": "1"}, Antigravity, FromDetected},
		{"ANTIGRAVITY_AGENT other than 1 isn't antigravity", "", map[string]string{"ANTIGRAVITY_AGENT": "0"}, CLI, FromDefault},
		{"copilot", "", map[string]string{"COPILOT_CLI": "1"}, Copilot, FromDetected},
		{"copilot by session id", "", map[string]string{"COPILOT_AGENT_SESSION_ID": "s"}, Copilot, FromDetected},
		{"copilot inside claude code is copilot", "", map[string]string{"CLAUDECODE": "1", "AI_AGENT": "claude-code_x", "COPILOT_CLI": "1"}, Copilot, FromDetected},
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
