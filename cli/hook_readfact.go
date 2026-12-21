package cli

import (
	"encoding/json"
	"strings"
	"unicode/utf8"

	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/readfact"
	"github.com/second-moment-ai/shmem/internal/usage"
)

const (
	// readQueryMaxRunes caps the read_query a read fact carries; the
	// whole question is in the fact's content.
	readQueryMaxRunes = 1000
)

// toolReadMeta adds to extra what a PostToolUse payload says about the
// read it records (see readfact's metadata keys): the label, which read
// it was and its query, and the facts it returned. The tool call's id and
// the fact it answered (types.MetaToolUseID, types.MetaParentFactID) come
// from the message tree, as for every Claude Code tool fact.
//
// For a Bash call, claimed are the CLI reads the hook claimed for it
// (claimBashRead): the first names the read and its question. A claimed
// read that returned nothing has no question recorded, so the question
// then comes from the command, as it does when nothing was claimed (usage
// recording off, or a command the parser alone counts as a read).
//
// The returned facts come from the usage log's retrievals rows for the
// call's tool-use id, which an MCP read records from the request and a
// `shmem ask` / `shmem query` gets from claimBashRead; when there are none
// (usage recording off, a client that sends no id), an MCP read's own
// answer is searched for the fact ids it names. A Bash call's output is
// not, since other commands on its line can print anything.
func toolReadMeta(p hookToolUseInput, claimed []usage.ClaimedRead, extra map[string]string) map[string]string {
	extra = readfact.Label(extra)
	set := func(k, v string) {
		if v = strings.TrimSpace(v); v != "" {
			extra[k] = v
		}
	}

	var input map[string]any
	_ = json.Unmarshal(p.ToolInput, &input)
	str := func(k string) string { s, _ := input[k].(string); return s }

	mcpTool := ""
	if p.ToolName == "Bash" {
		// The first read on the line whose query is known, else the
		// first read.
		var first bashRead
		for _, r := range bashReads(str("command")) {
			if r.sub != "" && (first.sub == "" || first.query == "" && r.query != "") {
				first = r
			}
		}
		if len(claimed) > 0 {
			c := claimed[0]
			sub := "ask"
			if c.Kind == usage.KindRecall {
				sub = "query"
			}
			if c.Question != "" || first.sub != sub {
				first = bashRead{sub: sub, query: c.Question}
			}
		}
		if first.sub != "" {
			set(readfact.KeyTool, "shmem "+first.sub)
			set(readfact.KeyQuery, clipRunes(first.query, readQueryMaxRunes))
		}
	} else if mcpTool = readfact.ToolName(p.ToolName); mcpTool != "" {
		set(readfact.KeyTool, mcpTool)
		q := str("question")
		if mcpTool == "recall_memory" {
			q = str("query")
		}
		set(readfact.KeyQuery, clipRunes(q, readQueryMaxRunes))
	}

	ids := usage.LoadReturnedByToolUse(projects.GetActiveDBPath(), p.ToolUseID, readfact.MaxReturned)
	if len(ids) == 0 && mcpTool != "" {
		resp := formatMCPToolResponse(p.ToolResponse)
		if !strings.HasPrefix(p.ToolName, "mcp__") {
			resp = formatBuiltinToolResponse(p.ToolName, p.ToolResponse)
		}
		ids = readfact.IDsIn(resp)
	}
	set(readfact.KeyReturned, readfact.JoinIDs(ids))
	return extra
}

// clipRunes returns s cut to at most n runes, marked with an ellipsis
// when cut.
func clipRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n]) + "…"
}

// bashCommandParsesAsRead reports whether a Bash call's command, as text,
// is a shmem read by readfact's parser: the test the capture would be
// labelled by if no read were claimed for it.
func bashCommandParsesAsRead(toolInput json.RawMessage) bool {
	var in struct {
		Command string `json:"command"`
	}
	if json.Unmarshal(toolInput, &in) != nil {
		return false
	}
	return readfact.IsReadCapture("[Bash] " + in.Command)
}
