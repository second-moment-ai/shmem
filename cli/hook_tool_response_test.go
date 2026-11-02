package cli

import (
	"encoding/json"
	"strings"
	"testing"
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

// Built-in tools keep their existing rendering: object responses are stored
// as the raw JSON they arrived as.
func TestFormatToolUseFact_BuiltinObjectResponseUnchanged(t *testing.T) {
	raw := `{"type":"text","file":{"filePath":"/src/main.go","content":"package main\n"}}`
	got := formatToolUseFact(hookToolUseInput{
		ToolName:     "Read",
		ToolInput:    json.RawMessage(`{"file_path":"/src/main.go"}`),
		ToolResponse: json.RawMessage(raw),
	})
	want := "[Read] /src/main.go\n" + raw
	if got != want {
		t.Errorf("got %q, want %q", got, want)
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
