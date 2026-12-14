package cli

import (
	"encoding/json"
	"testing"
)

// The results are Grok Build 1.0.112's, as its PostToolUse hook sent them,
// with paths and content shortened.
func TestFormatToolUseFact_GrokResults(t *testing.T) {
	cases := []struct {
		name, tool, input, response, want string
	}{
		{
			name:     "shell output drops the byte array and the exit line",
			tool:     "run_terminal_command",
			input:    `{"command":"wc -l notes.txt","description":"count"}`,
			response: `{"type":"Bash","output":[49,48,10],"output_for_prompt":"exit: 0\n      10 notes.txt\n","exit_code":0,"command":"wc -l notes.txt","truncated":false,"signal":null,"timed_out":false,"description":"count","current_dir":"/w","output_file":"/s/terminal/call_0.log","total_bytes":3}`,
			want:     `[run_terminal_command] {"command":"wc -l notes.txt","description":"count"}` + "\n10 notes.txt",
		},
		{
			name:     "failed shell command keeps its exit code",
			tool:     "run_terminal_command",
			input:    `{"command":"ls /nope"}`,
			response: `{"type":"Bash","output":[],"output_for_prompt":"exit: 1\nls: /nope: No such file or directory\n","exit_code":1,"command":"ls /nope","truncated":true,"signal":null,"timed_out":true,"current_dir":"/w","output_file":"/s/call_1.log","total_bytes":40}`,
			want:     `[run_terminal_command] {"command":"ls /nope"}` + "\nls: /nope: No such file or directory\n[exit code 1]\n[timed out]\n[output truncated; full output in /s/call_1.log]",
		},
		{
			name:     "shell output without the text copy is decoded from bytes",
			tool:     "run_terminal_command",
			input:    `{"command":"echo hi"}`,
			response: `{"type":"Bash","output":[104,105,10],"exit_code":0}`,
			want:     `[run_terminal_command] {"command":"echo hi"}` + "\nhi",
		},
		{
			name:     "silent shell command",
			tool:     "run_terminal_command",
			input:    `{"command":"true"}`,
			response: `{"type":"Bash","output":[],"output_for_prompt":"exit: 0\n","exit_code":0}`,
			want:     `[run_terminal_command] {"command":"true"}` + "\n[no output]",
		},
		{
			name:     "file read is the file, without line numbers",
			tool:     "read_file",
			input:    `{"target_file":"/w/notes.txt"}`,
			response: `{"type":"ReadFile","FileContent":{"content":"1→alpha\nbeta\n","content_concise":"1→alpha\nbeta\n","absolute_path":"/w/notes.txt","offset":null,"raw_output":"alpha\nbeta\n","total_lines":2}}`,
			want:     `[read_file] {"target_file":"/w/notes.txt"}` + "\nalpha\nbeta\n",
		},
		{
			name:     "failed read is its message",
			tool:     "read_file",
			input:    `{"target_file":"/w/gone.txt"}`,
			response: `{"type":"ReadFile","FileNotFound":"Error: /w/gone.txt does not exist."}`,
			want:     `[read_file] {"target_file":"/w/gone.txt"}` + "\nError: /w/gone.txt does not exist.",
		},
		{
			name:     "grep is one line per match",
			tool:     "grep",
			input:    `{"pattern":"NEEDLE","path":"/w"}`,
			response: `{"type":"GrepSearch","stdout":[60,62],"stderr":[],"exit_code":0,"match_count":2,"file_matches":[{"path":"/w/notes.txt","matches":[{"line_number":2,"content":"beta NEEDLE"},{"line_number":9,"content":"NEEDLE again"}]}]}`,
			want:     `[grep] {"path":"/w","pattern":"NEEDLE"}` + "\n/w/notes.txt:2: beta NEEDLE\n/w/notes.txt:9: NEEDLE again",
		},
		{
			name:     "grep with nothing found",
			tool:     "grep",
			input:    `{"pattern":"NEEDLE"}`,
			response: `{"type":"GrepSearch","stdout":[],"stderr":[],"exit_code":1,"match_count":0,"file_matches":[]}`,
			want:     `[grep] {"pattern":"NEEDLE"}` + "\n[no matches]",
		},
		{
			name:     "directory listing",
			tool:     "list_dir",
			input:    `{"target_directory":"/w"}`,
			response: `{"type":"ListDir","Content":{"content":"- /w/\n  - notes.txt","absolute_root_path":"/w"}}`,
			want:     `[list_dir] {"target_directory":"/w"}` + "\n- /w/\n  - notes.txt",
		},
		{
			name:     "edit is its old and new lines",
			tool:     "search_replace",
			input:    `{"file_path":"/w/notes.txt","old_string":"gamma","new_string":"gamma edited\ndelta"}`,
			response: `{"type":"SearchReplace","EditsApplied":{"old_string":"gamma","new_string":"gamma edited\ndelta","tool_output_for_prompt":"The file /w/notes.txt has been updated successfully.","absolute_path":"/w/notes.txt","edits":{"details":[{"old_string":"gamma","old_line":3,"new_string":"gamma edited\ndelta","new_line":3,"context_before":"alpha\n","context_after":"","line_prefix":""}]}}}`,
			want:     `[search_replace] {"file_path":"/w/notes.txt","new_string":"gamma edited\ndelta","old_string":"gamma"}` + "\n-gamma\n+gamma edited\n+delta",
		},
		{
			name:     "write of a new file is the content written",
			tool:     "write",
			input:    `{"file_path":"/w/new.txt","content":"fresh\nfile\n"}`,
			response: `{"type":"SearchReplace","EditsApplied":{"old_string":"","new_string":"fresh\nfile\n","tool_output_for_prompt":"ok","absolute_path":"/w/new.txt","edits":{"details":[{"old_string":"","old_line":1,"new_string":"fresh\nfile\n","new_line":1,"context_before":"","context_after":"","line_prefix":""}]}}}`,
			want:     `[write] {"content":"fresh\nfile\n","file_path":"/w/new.txt"}` + "\nfresh\nfile\n",
		},
		{
			name:     "edit that found nothing is its message",
			tool:     "search_replace",
			input:    `{"file_path":"/w/notes.txt"}`,
			response: `{"type":"SearchReplace","NoMatchesFound":{"message":"old_string not found in /w/notes.txt","file_path":"/w/notes.txt"}}`,
			want:     `[search_replace] {"file_path":"/w/notes.txt"}` + "\nold_string not found in /w/notes.txt",
		},
		{
			name:     "todo list",
			tool:     "todo_write",
			input:    `{"merge":false}`,
			response: `{"type":"Todo","TodosUpdated":{"summary_for_prompt":"- [in_progress] 1: survey tools\n","todos":[{"content":"survey tools","status":"in_progress"}],"state":{"todos":{}}}}`,
			want:     `[todo_write] {"merge":false}` + "\n- [in_progress] 1: survey tools\n",
		},
		{
			name:     "MCP result is its text",
			tool:     "shmem__recall_memory",
			input:    `{"tool_name":"shmem__recall_memory","tool_input":{"query":"marker"}}`,
			response: `{"type":"MCP","tool_name":"recall_memory","server_name":"shmem","output":{"OkayOutput":"Found 1 memories:\n\n1. the marker is 7731"},"_meta":{"shmem/readId":"r_1"}}`,
			want:     `[shmem__recall_memory] {"tool_input":{"query":"marker"},"tool_name":"shmem__recall_memory"}` + "\nFound 1 memories:\n\n1. the marker is 7731",
		},
		{
			name:     "MCP error",
			tool:     "shmem__share_facts",
			input:    `{"tool_name":"shmem__share_facts"}`,
			response: `{"type":"MCP","tool_name":"share_facts","server_name":"shmem","output":{"Error":"sharing is off"},"is_error":true}`,
			want:     `[shmem__share_facts] {"tool_name":"shmem__share_facts"}` + "\n[error] sharing is off",
		},
		{
			name:     "tool search",
			tool:     "search_tool",
			input:    `{"query":"ask_memory"}`,
			response: `{"type":"SearchTool","result_count":1,"content":"{\n  \"results\": []\n}"}`,
			want:     `[search_tool] {"query":"ask_memory"}` + "\n{\n  \"results\": []\n}",
		},
		{
			name:     "subagent result is what it reported",
			tool:     "spawn_subagent",
			input:    `{"description":"child"}`,
			response: `{"type":"SubagentCompleted","output":"The cert is written in deploy.sh.","subagent_id":"c1","subagent_type":"general-purpose","tool_calls":2,"turns":1,"duration_ms":423}`,
			want:     `[spawn_subagent] {"description":"child"}` + "\nThe cert is written in deploy.sh.",
		},
		{
			name:     "a kind with no rendering keeps its JSON",
			tool:     "web_search",
			input:    `{"query":"go toml"}`,
			response: `{"type":"WebSearch","Results":{"hits":3}}`,
			want:     `[web_search] {"query":"go toml"}` + "\n" + `{"type":"WebSearch","Results":{"hits":3}}`,
		},
		{
			name:     "an unknown outcome of a known kind keeps its JSON",
			tool:     "read_file",
			input:    `{"target_file":"/w/a"}`,
			response: `{"type":"ReadFile","SomethingNew":{"a":1}}`,
			want:     `[read_file] {"target_file":"/w/a"}` + "\n" + `{"type":"ReadFile","SomethingNew":{"a":1}}`,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := formatToolUseFact(hookToolUseInput{
				ToolName: c.tool, ToolInput: json.RawMessage(c.input), ToolResponse: json.RawMessage(c.response),
			})
			if got != c.want {
				t.Errorf("fact =\n%q\nwant\n%q", got, c.want)
			}
		})
	}
}

// Another agent's tool that happens to return a "type" Grok also uses is
// not Grok's unless it has Grok's fields.
func TestFormatGrokToolResponse_LeavesOtherShapesAlone(t *testing.T) {
	for _, raw := range []string{
		`{"type":"text","file":{"content":"x"}}`,
		`{"type":"Bash"}`,
		`{"type":"MCP","output":"plain"}`,
		`{"stdout":"x","stderr":""}`,
	} {
		var obj map[string]any
		if err := json.Unmarshal([]byte(raw), &obj); err != nil {
			t.Fatal(err)
		}
		if text, ok := formatGrokToolResponse(obj); ok {
			t.Errorf("%s rendered as %q, want left alone", raw, text)
		}
	}
}
