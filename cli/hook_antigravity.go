package cli

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/types"
)

// hookAntigravityStopInput is the JSON payload from Antigravity's Stop hook.
// Antigravity sends camelCase fields; the ones shmem uses are common to
// every event except fullyIdle, which only Stop carries. transcriptPath
// names the conversation's .system_generated/logs/transcript_full.jsonl.
type hookAntigravityStopInput struct {
	ConversationID string   `json:"conversationId"`
	Cwd            string   `json:"cwd"`
	WorkspacePaths []string `json:"workspacePaths"`
	TranscriptPath string   `json:"transcriptPath"`
	LastUserInput  string   `json:"lastUserInput"`
	FullyIdle      bool     `json:"fullyIdle"`
}

// antigravityStep is one line of an Antigravity transcript.jsonl. The user's
// prompt is a USER_INPUT step; the agent's prose is the content of its
// PLANNER_RESPONSE steps (those that only call tools have none).
type antigravityStep struct {
	StepIndex int    `json:"step_index"`
	Type      string `json:"type"`
	Content   string `json:"content"`
}

// antigravityTurn is one user prompt and the agent prose that followed it.
type antigravityTurn struct {
	step     int // the USER_INPUT's step_index
	prompt   string
	response string
	complete bool // a later prompt follows, so the agent has moved on
}

func newHookAntigravityStopCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "antigravity-stop",
		Short: "Save the turns of an Antigravity conversation (reads Stop JSON from stdin)",
		RunE: func(cmd *cobra.Command, args []string) (retErr error) {
			run := startHookRun(cmd, "Stop")
			defer func() { run.finish(retErr) }()
			input, err := io.ReadAll(os.Stdin)
			if err != nil {
				return run.skip(skipBadInput)
			}
			var payload hookAntigravityStopInput
			if err := json.Unmarshal(input, &payload); err != nil {
				return run.skip(skipBadInput)
			}
			cwd := payload.Cwd
			if cwd == "" && len(payload.WorkspacePaths) > 0 {
				cwd = payload.WorkspacePaths[0]
			}
			run.payload(payload.ConversationID, "", cwd)
			agent := resolveCallerAgent(cmd)

			// Each conversation's progress lives in one state file: Stop
			// can fire more than once per conversation, and, with queued
			// prompts, once for several turns.
			key := payload.ConversationID
			if key == "" {
				key = payload.TranscriptPath
			}
			if key == "" {
				return run.skip(skipNoKey)
			}
			unlock := lockAntigravityState(key)
			if unlock == nil {
				return run.skip(skipLocked) // another Stop for this conversation is saving; it or the next one catches up
			}
			defer unlock()
			st := loadAntigravityState(key)
			saved := false
			save := func(content string, src types.Source) error {
				saved = true
				return saveToMemory(content, src, cwd, agent, payload.ConversationID)
			}

			turns, _ := readAntigravityTurns(payload.TranscriptPath)
			if len(turns) == 0 {
				// No transcript to read: the payload still names the
				// prompt, so keep that much, once.
				prompt := cleanAntigravityPrompt(payload.LastUserInput)
				if prompt == "" || strings.HasPrefix(prompt, "/") || st.Fallback == hashPrompt(prompt) {
					return run.skip(skipNothingNew)
				}
				if err := save(prompt, types.SourceUser); err != nil {
					return err
				}
				st.Fallback = hashPrompt(prompt)
				saveAntigravityState(key, st)
				return nil
			}

			// A prompt is saved on the first Stop that sees it, so a
			// conversation abandoned mid-turn still keeps it. The reply
			// is saved once the turn is over: a later prompt follows
			// it, or the agent reports itself fully idle. State is
			// written after each save, so a run cut short resumes
			// where it stopped instead of saving turns again.
			for _, t := range turns {
				if t.step > st.Prompt {
					if t.prompt != "" && !strings.HasPrefix(t.prompt, "/") && st.Fallback != hashPrompt(t.prompt) {
						if err := save(t.prompt, types.SourceUser); err != nil {
							return err
						}
					}
					st.Prompt = t.step
					saveAntigravityState(key, st)
				}
				if t.step > st.Reply && (t.complete || payload.FullyIdle) {
					if len(t.response) >= 20 {
						if err := save(t.response, types.SourceLLM); err != nil {
							return err
						}
					}
					st.Reply = t.step
					saveAntigravityState(key, st)
				}
			}
			if saved {
				maybeSpawnSweep()
				maybeSpawnScan(cwd)
			} else {
				run.skip(skipNothingNew)
			}
			return nil
		},
	}
}

// readAntigravityTurns groups a transcript into turns, oldest first.
func readAntigravityTurns(path string) ([]antigravityTurn, error) {
	if path == "" {
		return nil, os.ErrNotExist
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var turns []antigravityTurn
	var replies []string
	flush := func() {
		if n := len(turns); n > 0 {
			turns[n-1].response = strings.TrimSpace(strings.Join(replies, "\n\n"))
		}
		replies = nil
	}
	r := bufio.NewReader(f)
	for {
		line, err := readJSONLLine(r, maxTranscriptLine)
		if err != nil {
			break
		}
		var s antigravityStep
		if line == nil || json.Unmarshal(line, &s) != nil {
			continue
		}
		switch s.Type {
		case "USER_INPUT":
			flush()
			if n := len(turns); n > 0 {
				turns[n-1].complete = true
			}
			turns = append(turns, antigravityTurn{step: s.StepIndex, prompt: cleanAntigravityPrompt(s.Content)})
		case "PLANNER_RESPONSE":
			if c := strings.TrimSpace(s.Content); c != "" && len(turns) > 0 {
				replies = append(replies, c)
			}
		}
	}
	flush()
	return turns, nil
}

// maxTranscriptLine bounds one transcript step held in memory. A longer
// line (a tool result embedding a huge file) is skipped, not fatal: the
// prompts and prose around it still parse.
const maxTranscriptLine = 16 << 20

// readJSONLLine returns the next line without its newline, or nil for a
// line longer than max, which it discards. io.EOF ends the file.
func readJSONLLine(r *bufio.Reader, max int) ([]byte, error) {
	var line []byte
	tooLong := false
	for {
		chunk, isPrefix, err := r.ReadLine()
		if err != nil {
			return nil, err
		}
		if !tooLong {
			if len(line)+len(chunk) > max {
				tooLong, line = true, nil
			} else {
				line = append(line, chunk...)
			}
		}
		if !isPrefix {
			break
		}
	}
	if tooLong {
		return nil, nil
	}
	return line, nil
}

// cleanAntigravityPrompt reduces a USER_INPUT to what the user typed.
// Antigravity wraps it in <USER_REQUEST> and appends blocks of its own, such
// as <USER_SETTINGS_CHANGE> when the model is switched.
func cleanAntigravityPrompt(s string) string {
	const open, close = "<USER_REQUEST>", "</USER_REQUEST>"
	if i := strings.Index(s, open); i >= 0 {
		rest := s[i+len(open):]
		if j := strings.Index(rest, close); j >= 0 {
			return strings.TrimSpace(rest[:j])
		}
	}
	return stripXMLBlocks(s, "USER_SETTINGS_CHANGE")
}

// antigravityState is how far shmem has saved one conversation: the
// step_index of the last prompt and the last reply saved, and the hash of a
// prompt saved from the payload when no transcript could be read.
type antigravityState struct {
	Prompt   int    `json:"prompt"`
	Reply    int    `json:"reply"`
	Fallback string `json:"fallback,omitempty"`
}

func antigravityStatePath(key string) string {
	sum := sha256.Sum256([]byte(key))
	return filepath.Join(projects.GetShmemRoot(), "hook-state", "antigravity", hex.EncodeToString(sum[:16]))
}

func hashPrompt(p string) string {
	sum := sha256.Sum256([]byte(p))
	return hex.EncodeToString(sum[:8])
}

func loadAntigravityState(key string) antigravityState {
	st := antigravityState{Prompt: -1, Reply: -1}
	data, err := os.ReadFile(antigravityStatePath(key))
	if err != nil {
		return st
	}
	_ = json.Unmarshal(data, &st)
	return st
}

func saveAntigravityState(key string, st antigravityState) {
	path := antigravityStatePath(key)
	if os.MkdirAll(filepath.Dir(path), 0o700) != nil {
		return
	}
	data, _ := json.Marshal(st)
	tmp := path + ".tmp"
	if os.WriteFile(tmp, append(data, '\n'), 0o600) == nil {
		_ = os.Rename(tmp, path)
	}
}

// lockAntigravityState serializes Stops for one conversation, so two that
// overlap can't both save the same turns. Nil when another holds it. A
// lock older than a minute outlived its hook (killed at its timeout) and
// is taken over.
func lockAntigravityState(key string) func() {
	path := antigravityStatePath(key) + ".lock"
	if os.MkdirAll(filepath.Dir(path), 0o700) != nil {
		return func() {} // fail open: a duplicate beats a lost turn
	}
	for attempt := 0; attempt < 2; attempt++ {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			f.Close()
			return func() { os.Remove(path) }
		}
		if !os.IsExist(err) {
			return func() {}
		}
		fi, serr := os.Stat(path)
		if serr != nil || time.Since(fi.ModTime()) < time.Minute {
			return nil
		}
		os.Remove(path)
	}
	return nil
}
