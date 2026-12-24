package cli

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/second-moment-ai/shmem/internal/agentnote"
)

func TestFormatToolUseFact_MCPToolResponse(t *testing.T) {
	const input = `{"question":"Paginate?"}`
	tests := []struct {
		name     string
		response string
		want     string // expected response part, after the summary line
	}{
		{
			name:     "plain string",
			response: `"Yes, paginate it.\nCursor based pagination please."`,
			want:     "Yes, paginate it.\nCursor based pagination please.",
		},
		{
			name:     "content block array",
			response: `[{"type":"text","text":"Yes, paginate it.\nCursor based pagination please."},{"type":"text","text":"Also keep the legacy offset parameter."}]`,
			want:     "Yes, paginate it.\nCursor based pagination please.\nAlso keep the legacy offset parameter.",
		},
		{
			name:     "call tool result object",
			response: `{"content":[{"type":"text","text":"Page size is 50.\nCursor expires after an hour."}],"isError":false}`,
			want:     "Page size is 50.\nCursor expires after an hour.",
		},
		{
			name:     "call tool result with isError",
			response: `{"content":[{"type":"text","text":"Invalid cursor.\nStart again from the first page."}],"isError":true}`,
			want:     "[error] Invalid cursor.\nStart again from the first page.",
		},
		{
			name:     "single content block object",
			response: `{"type":"text","text":"Next page:\nCursor abc123"}`,
			want:     "Next page:\nCursor abc123",
		},
		{
			name:     "non-text blocks",
			response: `[{"type":"text","text":"Here is the chart."},{"type":"image","data":"aGVsbG8=","mimeType":"image/png"},{"type":"resource","resource":{"uri":"file:///docs/pagination.md","text":"Cursor docs\nLimit defaults to 50."}},{"type":"resource_link","uri":"file:///docs/offset.md","name":"offset"}]`,
			want:     "Here is the chart.\n[image]\nCursor docs\nLimit defaults to 50.\n[resource_link file:///docs/offset.md]",
		},
		{
			name:     "unrelated object",
			response: `{"pages": 3, "note": "First page done.\nCursor saved.", "path": "C:\\new"}`,
			want:     `{"pages":3,"note":"First page done.` + "\n" + `Cursor saved.","path":"C:\\new"}`,
		},
		{
			name:     "call tool result with structuredContent",
			response: `{"content":[{"type":"text","text":"3 pages"}],"structuredContent":{"pages":3,"next":"Cursor abc\nexpires soon"}}`,
			want:     "3 pages\n" + `{"pages":3,"next":"Cursor abc` + "\n" + `expires soon"}`,
		},
		{
			name:     "object with content and other fields",
			response: `{"id":"PAGE-7","title":"Retry policy","content":[{"type":"text","text":"Back off.\nCursor resumes."}]}`,
			want:     `{"id":"PAGE-7","title":"Retry policy","content":[{"type":"text","text":"Back off.` + "\n" + `Cursor resumes."}]}`,
		},
		{
			name:     "domain record with a type field",
			response: `{"type":"issue","title":"Pagination breaks","body":"Page two is empty.\nCursor is lost."}`,
			want:     `{"type":"issue","title":"Pagination breaks","body":"Page two is empty.` + "\n" + `Cursor is lost."}`,
		},
		{
			name:     "array of domain records with type fields",
			response: `[{"type":"user","login":"alice"},{"type":"user","login":"bob"}]`,
			want:     `[{"type":"user","login":"alice"},{"type":"user","login":"bob"}]`,
		},
		{
			name:     "content array of non-MCP blocks",
			response: `{"content":[{"type":"paragraph","children":["Cursor pagination"]}]}`,
			want:     `{"content":[{"type":"paragraph","children":["Cursor pagination"]}]}`,
		},
		{
			name:     "array that is not content blocks",
			response: `["first line\nCursor line", 2]`,
			want:     "[\"first line\nCursor line\",2]",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := formatToolUseFact(hookToolUseInput{
				ToolName:     "mcp__demo__ask_user",
				ToolInput:    json.RawMessage(input),
				ToolResponse: json.RawMessage(tt.response),
			})
			summary := `[mcp__demo__ask_user] {"question":"Paginate?"}`
			if !strings.HasPrefix(got, summary+"\n") {
				t.Fatalf("missing summary line in:\n%s", got)
			}
			body := strings.TrimPrefix(got, summary+"\n")
			if body != tt.want {
				t.Errorf("response body:\n got: %q\nwant: %q", body, tt.want)
			}
			// An escaped backslash (\\) is legitimate JSON; any \n left once
			// those are removed is an escaped newline that should be real.
			if strings.Contains(strings.ReplaceAll(body, `\\`, ""), `\n`) {
				t.Errorf("response body still contains a \\n escape: %q", body)
			}
		})
	}
}

// The notes the MCP server appends to an ask_memory answer are for the
// agent in that turn. Captured with the answer, they would come back in
// later recalls and prompt the agent again.
func TestFormatToolUseFact_AskMemoryDropsAgentNotes(t *testing.T) {
	answer := "[single-session, 2 facts, retrieval=3ms, synthesis=40ms]\n\nThe limiter reset on deploy."
	text := agentnote.Append(agentnote.Append(answer, agentnote.Local("answers come from a local model", "Add a key.")), agentnote.TelemetryOffer)
	resp, _ := json.Marshal([]map[string]string{{"type": "text", "text": text}})
	for _, tool := range []string{"mcp__shmem__ask_memory", "mcp__plugin_shmem_shmem__ask_memory"} {
		got := formatToolUseFact(hookToolUseInput{
			ToolName:     tool,
			ToolInput:    json.RawMessage(`{"question":"what broke?"}`),
			ToolResponse: resp,
		})
		if !strings.HasSuffix(got, "\n"+answer) {
			t.Errorf("%s: fact = %q, want it to end with the answer and no notes", tool, got)
		}
	}
}

// recall_memory results carry the once-per-session embedding note; stored
// in the read fact, it would come back in later recalls as an instruction.
func TestFormatToolUseFact_RecallMemoryDropsAgentNotes(t *testing.T) {
	result := "Found 1 memories:\n\n1. [2026-01-01 10:00] (user) the limiter reset on deploy"
	text := agentnote.Append(result, agentnote.Embedding("embeddings (ollama/nomic-embed-text): connection refused; semantic search is off; recall is keyword-only"))
	resp, _ := json.Marshal([]map[string]string{{"type": "text", "text": text}})
	got := formatToolUseFact(hookToolUseInput{
		ToolName:     "mcp__shmem__recall_memory",
		ToolInput:    json.RawMessage(`{"query":"limiter"}`),
		ToolResponse: resp,
	})
	if !strings.HasSuffix(got, "\n"+result) || strings.Contains(got, "shown once per session") {
		t.Errorf("fact = %q, want it to end with the result and no note", got)
	}
}

// Built-in tools answer with objects whose shape depends on the tool. Known
// shapes are stored as the text they carry, with real newlines, so the first
// word of every line is indexed under its own spelling.
func TestFormatToolUseFact_BuiltinObjectResponse(t *testing.T) {
	tests := []struct {
		name     string
		tool     string
		input    string
		response string
		want     string // whole fact: summary line, then rendered response
	}{
		{
			name:     "bash stdout",
			tool:     "Bash",
			input:    `{"command":"make check"}`,
			response: `{"stdout":"go vet ./...\nLinting passed with no warnings\nCoverage: 81.4% of statements","stderr":"","interrupted":false,"isImage":false,"noOutputExpected":false}`,
			want:     "[Bash] make check\ngo vet ./...\nLinting passed with no warnings\nCoverage: 81.4% of statements",
		},
		{
			name:     "bash stdout and stderr",
			tool:     "Bash",
			input:    `{"command":"go test ./..."}`,
			response: `{"stdout":"ok  \tpkg/a\n","stderr":"warning: cache miss\nRetrying download\n","interrupted":false}`,
			want:     "[Bash] go test ./...\nok  \tpkg/a\n[stderr] warning: cache miss\nRetrying download",
		},
		{
			name:     "bash interrupted",
			tool:     "Bash",
			input:    `{"command":"sleep 600"}`,
			response: `{"stdout":"","stderr":"","interrupted":true}`,
			want:     "[Bash] sleep 600\n[interrupted]",
		},
		{
			name:     "bash image output",
			tool:     "Bash",
			input:    `{"command":"cat chart.png"}`,
			response: `{"stdout":"iVBORw0KGgo=","stderr":"","interrupted":false,"isImage":true}`,
			want:     "[Bash] cat chart.png\n[image]",
		},
		{
			// Short enough that the summary alone is under the hook's
			// 20-character minimum, so the marker is what keeps it stored.
			name:     "bash empty output",
			tool:     "Bash",
			input:    `{"command":"git add ."}`,
			response: `{"stdout":"","stderr":"","interrupted":false,"isImage":false,"noOutputExpected":false}`,
			want:     "[Bash] git add .\n[no output]",
		},
		{
			name:     "bash exit code meaning",
			tool:     "Bash",
			input:    `{"command":"grep TODO notes.txt"}`,
			response: `{"stdout":"","stderr":"","interrupted":false,"isImage":false,"returnCodeInterpretation":"No matches found","noOutputExpected":false}`,
			want:     "[Bash] grep TODO notes.txt\n[No matches found]",
		},
		{
			name:     "bash background task",
			tool:     "Bash",
			input:    `{"command":"npm run dev"}`,
			response: `{"stdout":"","stderr":"","interrupted":false,"isImage":false,"noOutputExpected":false,"backgroundTaskId":"bash_1"}`,
			want:     "[Bash] npm run dev\n[background task bash_1]",
		},
		{
			name:     "bash output saved to a file",
			tool:     "Bash",
			input:    `{"command":"make test"}`,
			response: `{"stdout":"ok  \tpkg/a\nok  \tpkg/b","stderr":"","interrupted":false,"isImage":false,"noOutputExpected":false,"persistedOutputPath":"/home/user/.claude/tool-results/b1.txt","persistedOutputSize":62276}`,
			want:     "[Bash] make test\nok  \tpkg/a\nok  \tpkg/b\n[output truncated; full output in /home/user/.claude/tool-results/b1.txt]",
		},
		{
			name:     "bash edits files",
			tool:     "Bash",
			input:    `{"command":"sed -i '' s/ok/good/ notes.md"}`,
			response: `{"stdout":"","stderr":"","interrupted":false,"isImage":false,"noOutputExpected":false,"bashEditDiff":{"files":[{"filePath":"/src/notes.md","hunks":[{"oldStart":1,"oldLines":2,"newStart":1,"newLines":2,"lines":[" Unrelated preamble","-Coverage ok","+Coverage good"]}]}],"moreFiles":2,"shared":true}}`,
			want:     "[Bash] sed -i '' s/ok/good/ notes.md\n[edited /src/notes.md]\n Unrelated preamble\n-Coverage ok\n+Coverage good\n[and 2 more files edited]",
		},
		{
			name:     "bash edit diff unavailable",
			tool:     "Bash",
			input:    `{"command":"git status"}`,
			response: `{"stdout":"On branch main","stderr":"","interrupted":false,"isImage":false,"noOutputExpected":false,"bashEditDiff":{"files":[],"moreFiles":0,"unavailable":true}}`,
			want:     "[Bash] git status\nOn branch main",
		},
		{
			name:     "read text file",
			tool:     "Read",
			input:    `{"file_path":"/src/main.go"}`,
			response: `{"type":"text","file":{"filePath":"/src/main.go","content":"package main\n\nfunc main() {}\n","numLines":4,"startLine":1,"totalLines":4}}`,
			want:     "[Read] /src/main.go\npackage main\n\nfunc main() {}\n",
		},
		{
			name:     "read image",
			tool:     "Read",
			input:    `{"file_path":"/src/logo.png"}`,
			response: `{"type":"image","file":{"base64":"iVBORw0KGgo=","type":"image/png","originalSize":8}}`,
			want:     "[Read] /src/logo.png\n[image]",
		},
		{
			name:     "read notebook falls back to JSON",
			tool:     "Read",
			input:    `{"file_path":"/src/nb.ipynb"}`,
			response: `{"type":"notebook","file":{"filePath":"/src/nb.ipynb","cells":[{"source":"import os\nCleanup()"}]}}`,
			want:     "[Read] /src/nb.ipynb\n" + `{"type":"notebook","file":{"filePath":"/src/nb.ipynb","cells":[{"source":"import os` + "\n" + `Cleanup()"}]}}`,
		},
		{
			name:     "grep content mode",
			tool:     "Grep",
			input:    `{"pattern":"TODO","path":"/src"}`,
			response: `{"mode":"content","numFiles":0,"filenames":[],"content":"/src/a.go:3:// TODO retry\n/src/b.go:9:// TODO Cleanup","numLines":2}`,
			want:     "[Grep] TODO in /src\n/src/a.go:3:// TODO retry\n/src/b.go:9:// TODO Cleanup",
		},
		{
			name:     "grep content mode with a limit",
			tool:     "Grep",
			input:    `{"pattern":"func","path":"/src"}`,
			response: `{"mode":"content","numFiles":0,"filenames":[],"content":"/src/a.go:3:func main() {}","numLines":1,"totalLines":9,"appliedLimit":1}`,
			want:     "[Grep] func in /src\n/src/a.go:3:func main() {}\n[limited to 1]",
		},
		{
			name:     "grep no matches",
			tool:     "Grep",
			input:    `{"pattern":"TODO"}`,
			response: `{"mode":"files_with_matches","filenames":[],"numFiles":0,"totalFiles":0}`,
			want:     "[Grep] TODO in .\n[no matches]",
		},
		{
			name:     "read empty file",
			tool:     "Read",
			input:    `{"file_path":"/a"}`,
			response: `{"type":"text","file":{"filePath":"/a","content":"","numLines":0,"startLine":1,"totalLines":0}}`,
			want:     "[Read] /a\n[no output]",
		},
		{
			name:     "grep files mode",
			tool:     "Grep",
			input:    `{"pattern":"TODO"}`,
			response: `{"mode":"files_with_matches","filenames":["/src/a.go","/src/b.go"],"numFiles":2}`,
			want:     "[Grep] TODO in .\n/src/a.go\n/src/b.go",
		},
		{
			name:     "glob truncated",
			tool:     "Glob",
			input:    `{"pattern":"**/*.go"}`,
			response: `{"filenames":["/src/a.go","/src/b.go"],"durationMs":12,"numFiles":2,"truncated":true}`,
			want:     "[Glob] **/*.go\n/src/a.go\n/src/b.go\n[truncated]",
		},
		{
			name:     "edit renders the patch, not the original file",
			tool:     "Edit",
			input:    `{"file_path":"/src/main.go"}`,
			response: `{"filePath":"/src/main.go","oldString":"Coverage ok","newString":"Coverage good\nVetting ok","originalFile":"Unrelated preamble\nCoverage ok\n","structuredPatch":[{"oldStart":1,"oldLines":2,"newStart":1,"newLines":3,"lines":[" Unrelated preamble","-Coverage ok","+Coverage good","+Vetting ok"]}],"userModified":false,"replaceAll":false}`,
			want:     "[Edit] /src/main.go\n Unrelated preamble\n-Coverage ok\n+Coverage good\n+Vetting ok",
		},
		{
			name:     "edit without a patch",
			tool:     "Edit",
			input:    `{"file_path":"/src/main.go"}`,
			response: `{"filePath":"/src/main.go","oldString":"Coverage ok","newString":"Coverage good","structuredPatch":[]}`,
			want:     "[Edit] /src/main.go\nCoverage ok\nCoverage good",
		},
		{
			name:     "write",
			tool:     "Write",
			input:    `{"file_path":"/src/notes.md"}`,
			response: `{"type":"create","filePath":"/src/notes.md","content":"# Notes\nLinting is strict.\n","structuredPatch":[],"originalFile":null,"userModified":false}`,
			want:     "[Write] /src/notes.md\n# Notes\nLinting is strict.\n",
		},
		{
			name:     "unknown tool object falls back to unescaped JSON",
			tool:     "WebFetch",
			input:    `{"url":"https://example.com"}`,
			response: `{"code":200,"result":"Title\nLinting guide","path":"C:\\new"}`,
			want:     "[WebFetch] https://example.com\n" + `{"code":200,"result":"Title` + "\n" + `Linting guide","path":"C:\\new"}`,
		},
		{
			name:     "known tool with an unexpected shape falls back to unescaped JSON",
			tool:     "Bash",
			input:    `{"command":"make"}`,
			response: `{"output":"built\nLinting passed","exit_code":0}`,
			want:     "[Bash] make\n" + `{"output":"built` + "\n" + `Linting passed","exit_code":0}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := formatToolUseFact(hookToolUseInput{
				ToolName:     tt.tool,
				ToolInput:    json.RawMessage(tt.input),
				ToolResponse: json.RawMessage(tt.response),
			})
			if got != tt.want {
				t.Errorf("fact:\n got: %q\nwant: %q", got, tt.want)
			}
			if strings.Contains(strings.ReplaceAll(got, `\\`, ""), `\n`) {
				t.Errorf("fact still contains a \\n escape: %q", got)
			}
		})
	}
}

func TestFormatToolUseFact_MCPMultilineInput(t *testing.T) {
	got := formatToolUseFact(hookToolUseInput{
		ToolName:     "mcp__demo__ask_user",
		ToolInput:    json.RawMessage(`{"question":"Paginate?\nCursor or offset?"}`),
		ToolResponse: json.RawMessage(`"Cursor."`),
	})
	want := "[mcp__demo__ask_user] {\"question\":\"Paginate?\nCursor or offset?\"}\nCursor."
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestFormatMCPToolResponse_Empty(t *testing.T) {
	for _, raw := range []string{``, `null`, `""`} {
		if got := formatMCPToolResponse(json.RawMessage(raw)); got != "" {
			t.Errorf("formatMCPToolResponse(%q) = %q, want empty", raw, got)
		}
	}
}
