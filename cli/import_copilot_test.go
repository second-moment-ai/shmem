package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/ignore"
	"github.com/second-moment-ai/shmem/internal/types"
)

// Sessions in the shapes Copilot CLI wrote to
// ~/.copilot/session-state/<id>/events.jsonl, with invented content.
// CWD stands for the folder the session ran in.
const (
	// 1.0.129: a turn with tool calls and a sub-agent, a message sent while
	// the agent was working, then a second turn.
	copilotSessionNew = `{"type":"session.start","data":{"sessionId":"s1","version":1,"copilotVersion":"1.0.129","context":{"cwd":"CWD"}},"timestamp":"2026-03-01T10:00:00.000Z"}
{"type":"user.message","data":{"content":"Why do all the counts come out as zero?","delivery":"idle"},"timestamp":"2026-03-01T10:00:01.000Z"}
{"type":"assistant.message","data":{"messageId":"m1","content":"Let me look at the two files.","toolRequests":[{"name":"bash"}]},"timestamp":"2026-03-01T10:00:02.000Z"}
{"type":"tool.execution_start","data":{"toolCallId":"c1","toolName":"bash","arguments":{"command":"head -1 genes.gtf genome.fa"}},"timestamp":"2026-03-01T10:00:03.000Z"}
{"type":"tool.execution_complete","data":{"toolCallId":"c1","success":true,"result":{"content":"chr1 ... >1"}},"timestamp":"2026-03-01T10:00:04.000Z"}
{"type":"tool.execution_start","data":{"toolCallId":"c2","toolName":"task","arguments":{"description":"Check the other samples","prompt":"Check every sample."}},"timestamp":"2026-03-01T10:00:05.000Z"}
{"type":"user.message","agentId":"sub1","data":{"content":"Check every sample.","delivery":"idle","source":"agent-s1"},"timestamp":"2026-03-01T10:00:06.000Z"}
{"type":"tool.execution_start","agentId":"sub1","data":{"toolCallId":"c3","toolName":"grep","arguments":{"pattern":"^chr","path":"samples/annotations"}},"timestamp":"2026-03-01T10:00:07.000Z"}
{"type":"tool.execution_complete","agentId":"sub1","data":{"toolCallId":"c3","success":true,"result":{"content":"12 files"}},"timestamp":"2026-03-01T10:00:08.000Z"}
{"type":"assistant.message","agentId":"sub1","data":{"messageId":"m2","content":"All twelve samples use the chr prefix."},"timestamp":"2026-03-01T10:00:09.000Z"}
{"type":"tool.execution_complete","data":{"toolCallId":"c2","success":true,"result":{"content":"All twelve samples use the chr prefix."}},"timestamp":"2026-03-01T10:00:10.000Z"}
{"type":"user.message","data":{"content":"Fix the annotation, not the genome.","delivery":"steering"},"timestamp":"2026-03-01T10:00:11.000Z"}
{"type":"tool.execution_start","data":{"toolCallId":"c4","toolName":"read_bash","arguments":{"shellId":"0","delay":0}},"timestamp":"2026-03-01T10:00:12.000Z"}
{"type":"tool.execution_complete","data":{"toolCallId":"c4","success":true,"result":{"content":""}},"timestamp":"2026-03-01T10:00:12.500Z"}
{"type":"assistant.message","checkpoint":true,"data":{"messageId":"m1","content":"Let me look at the two files."},"timestamp":"2026-03-01T10:00:12.600Z"}
{"type":"assistant.message","data":{"messageId":"m3","content":"The names didn't match. I removed the prefix from the annotation."},"timestamp":"2026-03-01T10:00:13.000Z"}
{"type":"user.message","data":{"content":"Write that down in notes.md","delivery":"idle"},"timestamp":"2026-03-01T10:05:00.000Z"}
{"type":"tool.execution_start","data":{"toolCallId":"c5","toolName":"apply_patch","arguments":"*** Begin Patch\n*** Update File: docs/notes.md\n+Chromosome names must match.\n*** End Patch\n"},"timestamp":"2026-03-01T10:05:01.000Z"}
{"type":"tool.execution_complete","data":{"toolCallId":"c5","success":true,"result":{"content":"Updated 1 file(s)"}},"timestamp":"2026-03-01T10:05:02.000Z"}
{"type":"assistant.message","data":{"messageId":"m4","content":"Added the rule about chromosome names to the notes."},"timestamp":"2026-03-01T10:05:03.000Z"}
`
	// A message queued until the turn under way was over.
	copilotSessionQueued = `{"type":"user.message","data":{"content":"Count the reads in each file.","delivery":"idle"},"timestamp":"2026-03-01T10:00:01.000Z"}
{"type":"assistant.message","data":{"content":"There are twelve files with reads in them."},"timestamp":"2026-03-01T10:00:02.000Z"}
{"type":"user.message","data":{"content":"Now sort them by size.","delivery":"queued"},"timestamp":"2026-03-01T10:00:03.000Z"}
{"type":"assistant.message","data":{"content":"Sorted, with the largest file first."},"timestamp":"2026-03-01T10:00:04.000Z"}
`
	// 1.0.24: no delivery, and a sub-agent's events are marked only by the
	// call that started it.
	copilotSessionOld = `{"type":"session.start","data":{"sessionId":"s2","version":1,"copilotVersion":"1.0.24","context":{"cwd":"CWD"}},"timestamp":"2026-01-10T09:00:00.000Z"}
{"type":"user.message","data":{"content":"Compare the two trimming settings."},"timestamp":"2026-01-10T09:00:01.000Z"}
{"type":"assistant.message","data":{"messageId":"m1","content":"I'll have a helper run both.","toolRequests":[{"name":"task"}]},"timestamp":"2026-01-10T09:00:02.000Z"}
{"type":"tool.execution_start","data":{"toolCallId":"t1","toolName":"task","arguments":{"description":"Run both settings"}},"timestamp":"2026-01-10T09:00:03.000Z"}
{"type":"assistant.message","data":{"messageId":"m2","content":"The helper's own words.","parentToolCallId":"t1"},"timestamp":"2026-01-10T09:00:04.000Z"}
{"type":"tool.execution_complete","data":{"toolCallId":"t1","success":true,"result":{"content":"The stricter one keeps 4% fewer reads."}},"timestamp":"2026-01-10T09:00:05.000Z"}
{"type":"assistant.message","data":{"messageId":"m3","content":"Use the looser setting: it keeps more reads."},"timestamp":"2026-01-10T09:00:06.000Z"}
{"type":"tool.execution_start","data":{"toolCallId":"t2","toolName":"bash","arguments":{"command":"make figures --all"}},"timestamp":"2026-01-10T09:00:07.000Z"}
`
)

// copilotHome is a machine with Copilot CLI's sessions, by session id, and
// an empty shmem store. Each session's CWD is a folder named after project.
func copilotHome(t *testing.T, project string, sessions map[string]string) (cwd string) {
	t.Helper()
	base := t.TempDir()
	t.Setenv("HOME", filepath.Join(base, "home"))
	t.Setenv("COPILOT_HOME", filepath.Join(base, "copilot"))
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(base, "claude"))
	t.Setenv("SHMEM_ROOT", filepath.Join(base, "shmem"))
	t.Setenv("SHMEM_DB_PATH", "")
	t.Setenv("SHMEM_INCOGNITO", "")
	t.Setenv("SHMEM_SCAN", "off")
	t.Cleanup(func() { importScope = importFilter{} })
	cwd = filepath.Join(base, "work", project)
	if err := os.MkdirAll(cwd, 0o755); err != nil {
		t.Fatal(err)
	}
	for id, events := range sessions {
		writeCopilotSession(t, id, strings.ReplaceAll(events, "CWD", cwd))
	}
	return cwd
}

func writeCopilotSession(t *testing.T, id, events string) string {
	t.Helper()
	path := filepath.Join(copilotConfigDir(), "session-state", id, "events.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(events), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// said renders facts as "source: content" in the order they happened.
func said(facts []types.Fact) []string {
	facts = slices.Clone(facts)
	slices.SortStableFunc(facts, func(a, b types.Fact) int { return a.Timestamp.Compare(b.Timestamp) })
	var out []string
	for _, f := range facts {
		out = append(out, fmt.Sprintf("%s: %s", f.Source, f.Content))
	}
	return out
}

func wantSaid(t *testing.T, facts []types.Fact, want []string) {
	t.Helper()
	if got := said(facts); !slices.Equal(got, want) {
		t.Errorf("got:\n  %s\nwant:\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
}

func TestParseCopilotSession(t *testing.T) {
	copilotHome(t, "rnaseq", nil)
	for _, c := range []struct {
		name, events string
		want         []string
	}{
		{"current", copilotSessionNew, []string{
			"user: Why do all the counts come out as zero?",
			"tool: [Bash] head -1 genes.gtf genome.fa",
			"tool: [Grep] ^chr in samples/annotations",
			"tool: [Agent] Check the other samples\nAll twelve samples use the chr prefix.",
			"user: Fix the annotation, not the genome.",
			"llm: Let me look at the two files.\n\nThe names didn't match. I removed the prefix from the annotation.",
			"user: Write that down in notes.md",
			"tool: [Edit] docs/notes.md",
			"llm: Added the rule about chromosome names to the notes.",
		}},
		{"1.0.24, with a call that never finished", copilotSessionOld, []string{
			"user: Compare the two trimming settings.",
			"tool: [Agent] Run both settings\nThe stricter one keeps 4% fewer reads.",
			"llm: I'll have a helper run both.\n\nUse the looser setting: it keeps more reads.",
			"tool: [Bash] make figures --all",
		}},
		{"a queued message, before shmem's hooks", copilotSessionQueued, []string{
			"user: Count the reads in each file.",
			"llm: There are twelve files with reads in them.",
			"user: Now sort them by size.",
			"llm: Sorted, with the largest file first.",
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			path := writeCopilotSession(t, "s1", c.events)
			facts, err := parseCopilotSession(path, time.Time{}, ignore.Builtin())
			if err != nil {
				t.Fatal(err)
			}
			wantSaid(t, facts, c.want)
			for _, f := range facts {
				if f.CallerAgent != "copilot-cli" || f.Metadata["imported_from"] != "copilot" {
					t.Errorf("%q is labelled %q, imported from %q", f.Content, f.CallerAgent, f.Metadata["imported_from"])
				}
				want := "s1"
				if strings.HasPrefix(f.Content, "[Grep]") {
					want = "sub1" // the sub-agent's call, as the hooks record it
				}
				if f.Metadata["session_id"] != want {
					t.Errorf("%q is in session %q, want %q", f.Content, f.Metadata["session_id"], want)
				}
			}
		})
	}
}

// Copilot CLI writes some messages in the user's role itself.
func TestParseCopilotSession_OnlyThePersonsWordsAreTheirs(t *testing.T) {
	copilotHome(t, "rnaseq", nil)
	line := func(extra, content string) string {
		return `{"type":"user.message","data":{"content":"` + content + `","delivery":"idle"` + extra + `},"timestamp":"2026-03-01T10:00:00.000Z"}` + "\n"
	}
	path := writeCopilotSession(t, "s1",
		line(`,"source":"skill-pdf"`, "Instructions for reading PDF files.")+
			line(`,"isAutopilotContinuation":true`, "Continue working on the task.")+
			line(`,"agentAuthored":true`, "Kickoff written by another agent.")+
			line("", "/model and pick another one")+
			line("", "<system-reminder>Some harness text.</system-reminder>")+
			line("", "This one was typed by the person."))
	facts, err := parseCopilotSession(path, time.Time{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	wantSaid(t, facts, []string{"user: This one was typed by the person."})
}

func TestRunImportCopilot(t *testing.T) {
	copilotHome(t, "RNAseq", map[string]string{"s1": copilotSessionNew, "s2": copilotSessionOld})

	if err := runImportCopilot(time.Time{}, true, ""); err != nil {
		t.Fatal(err)
	}
	if unifiedDBExists(filepath.Join(os.Getenv("SHMEM_ROOT"), "db")) {
		t.Fatal("a dry run wrote a store")
	}
	for range 2 { // importing again adds nothing
		if err := runImportCopilot(time.Time{}, false, ""); err != nil {
			t.Fatal(err)
		}
		facts := importedFacts(t)
		if len(facts) != 13 {
			t.Fatalf("got %d facts, want 13:\n%s", len(facts), strings.Join(said(facts), "\n"))
		}
		for _, f := range facts {
			if f.Project != "rnaseq" {
				t.Errorf("%q filed under %q, want rnaseq", f.Content, f.Project)
			}
		}
	}
}

func TestRunImportCopilot_Since(t *testing.T) {
	copilotHome(t, "rnaseq", map[string]string{"s1": copilotSessionNew})
	since := time.Date(2026, 3, 1, 10, 4, 0, 0, time.UTC)
	if err := runImportCopilot(since, false, "elsewhere"); err != nil {
		t.Fatal(err)
	}
	facts := importedFacts(t)
	wantSaid(t, facts, []string{
		"user: Write that down in notes.md",
		"tool: [Edit] docs/notes.md",
		"llm: Added the rule about chromosome names to the notes.",
	})
	if len(facts) > 0 && facts[0].Project != "elsewhere" {
		t.Errorf("--project ignored: filed under %q", facts[0].Project)
	}
}

func TestRunImportCopilot_DirFilter(t *testing.T) {
	cwd := copilotHome(t, "rnaseq", map[string]string{"s1": copilotSessionNew})
	writeCopilotSession(t, "s2", strings.ReplaceAll(copilotSessionOld, "CWD", filepath.Join(filepath.Dir(cwd), "other")))
	f, err := newImportFilter(cwd)
	if err != nil {
		t.Fatal(err)
	}
	importScope = f
	if err := runImportCopilot(time.Time{}, false, ""); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(said(importedFacts(t)), "\n"); !strings.Contains(got, "come out as zero") || strings.Contains(got, "trimming settings") {
		t.Errorf("--dir took the wrong sessions:\n%s", got)
	}
}

// A session the hooks saved as it ran is on disk too, and importing it must
// add nothing.
func TestRunImportCopilot_SkipsWhatTheHooksSaved(t *testing.T) {
	now := time.Now().UTC()
	at := func(s int) string { return now.Add(time.Duration(s) * time.Second).Format("2006-01-02T15:04:05.000Z") }
	stop := now.Add(9 * time.Second).Truncate(time.Millisecond)
	// Two messages while the agent worked, the second queued, and one Stop.
	events := `{"type":"session.start","data":{"context":{"cwd":"CWD"}},"timestamp":"` + at(0) + `"}
{"type":"hook.start","data":{"hookType":"userPromptSubmitted","input":{"timestamp":1}},"timestamp":"` + at(1) + `"}
{"type":"user.message","data":{"content":"Plot the coverage per sample.","delivery":"idle"},"timestamp":"` + at(1) + `"}
{"type":"assistant.message","data":{"content":"I'll start with the first sample."},"timestamp":"` + at(2) + `"}
{"type":"tool.execution_start","data":{"toolCallId":"c1","toolName":"create","arguments":{"path":"CWD/plot_coverage.py","file_text":"x"}},"timestamp":"` + at(3) + `"}
{"type":"tool.execution_complete","data":{"toolCallId":"c1","success":true,"result":{"content":"Created file"}},"timestamp":"` + at(4) + `"}
{"type":"tool.execution_start","agentId":"sub1","data":{"toolCallId":"c2","toolName":"bash","arguments":{"command":"python plot_coverage.py"}},"timestamp":"` + at(5) + `"}
{"type":"tool.execution_complete","agentId":"sub1","data":{"toolCallId":"c2","success":true,"result":{"content":"ok"}},"timestamp":"` + at(6) + `"}
{"type":"user.message","data":{"content":"Use a log scale for it.","delivery":"queued"},"timestamp":"` + at(7) + `"}
{"type":"assistant.message","data":{"content":"Plotted all of them on a log scale."},"timestamp":"` + at(8) + `"}
{"type":"hook.start","data":{"hookType":"agentStop","input":{"timestamp":` + fmt.Sprint(stop.UnixMilli()) + `}},"timestamp":"` + at(9) + `"}
`
	cwd := copilotHome(t, "rnaseq", map[string]string{"s1": events})
	path := filepath.Join(copilotConfigDir(), "session-state", "s1", "events.jsonl")

	hook := func(event string, fields map[string]any) {
		fields["hook_event_name"], fields["cwd"] = event, cwd
		if fields["session_id"] == nil {
			fields["session_id"] = "s1"
		}
		payload, _ := json.Marshal(fields)
		runCopilotHook(t, filepath.Join(os.Getenv("SHMEM_ROOT"), "db"), string(payload))
	}
	hook("UserPromptSubmit", map[string]any{"prompt": "Plot the coverage per sample."})
	hook("PostToolUse", map[string]any{"tool_use_id": "c1", "tool_name": "Write", "tool_input": map[string]any{"path": cwd + "/plot_coverage.py", "file_text": "x"}, "tool_result": map[string]any{"text_result_for_llm": "Created file"}})
	hook("PostToolUse", map[string]any{"session_id": "sub1", "agent_id": "sub1", "tool_use_id": "c2", "tool_name": "Bash", "tool_input": map[string]any{"command": "python plot_coverage.py"}, "tool_result": map[string]any{"text_result_for_llm": "ok"}})
	hook("UserPromptSubmit", map[string]any{"prompt": "Use a log scale for it."})
	hook("Stop", map[string]any{"timestamp": stop.Format("2006-01-02T15:04:05.000Z"), "transcript_path": path})
	live := said(importedFacts(t))
	if len(live) != 5 {
		t.Fatalf("the hooks saved %d facts, want 5:\n%s", len(live), strings.Join(live, "\n"))
	}

	if err := runImportCopilot(time.Time{}, false, ""); err != nil {
		t.Fatal(err)
	}
	if after := said(importedFacts(t)); len(after) != len(live) {
		t.Errorf("the import added %d facts to what the hooks saved:\n%s", len(after)-len(live), strings.Join(after, "\n"))
	}
}

func TestInstall_ImportsCopilotSessions(t *testing.T) {
	installSandbox(t)
	writeCopilotSession(t, "s1", strings.ReplaceAll(copilotSessionNew, "CWD", t.TempDir()))
	out := runInstallCaptured(t, installOpts{})
	if !strings.Contains(out, "Copilot CLI sessions (1)") || !strings.Contains(out, "9 memories") {
		t.Errorf("install didn't import the past session:\n%s", out)
	}
}
