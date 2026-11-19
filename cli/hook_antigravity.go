package cli

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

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
		RunE: func(cmd *cobra.Command, args []string) error {
			input, err := io.ReadAll(os.Stdin)
			if err != nil {
				return nil
			}
			var payload hookAntigravityStopInput
			if err := json.Unmarshal(input, &payload); err != nil {
				return nil
			}
			cwd := payload.Cwd
			if cwd == "" && len(payload.WorkspacePaths) > 0 {
				cwd = payload.WorkspacePaths[0]
			}
			agent := resolveCallerAgent(cmd)

			turns, err := readAntigravityTurns(payload.TranscriptPath)
			if err != nil || len(turns) == 0 {
				// No transcript to read: the payload still names the
				// prompt, so keep that much.
				prompt := cleanAntigravityPrompt(payload.LastUserInput)
				if prompt == "" || shouldSkipHookEvent("Stop", cwd, payload.ConversationID+"\x00"+prompt) {
					return nil
				}
				return saveToMemory(prompt, types.SourceUser, cwd, agent, payload.ConversationID)
			}

			// Stop can fire more than once per conversation (and, with
			// queued prompts, once for several turns), so a per-
			// conversation cursor records the last turn saved. A turn is
			// saved once it is over: a later prompt follows it, or the
			// agent reports itself fully idle.
			cursor := loadAntigravityCursor(payload.ConversationID)
			last := cursor
			for _, t := range turns {
				if t.step <= cursor {
					continue
				}
				if !t.complete && !payload.FullyIdle {
					break
				}
				if t.prompt != "" && !strings.HasPrefix(t.prompt, "/") {
					if err := saveToMemory(t.prompt, types.SourceUser, cwd, agent, payload.ConversationID); err != nil {
						return err
					}
				}
				if len(t.response) >= 20 {
					if err := saveToMemory(t.response, types.SourceLLM, cwd, agent, payload.ConversationID); err != nil {
						return err
					}
				}
				last = t.step
			}
			if last != cursor {
				saveAntigravityCursor(payload.ConversationID, last)
				maybeSpawnSweep()
				maybeSpawnScan(cwd)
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
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	for sc.Scan() {
		var s antigravityStep
		if json.Unmarshal(sc.Bytes(), &s) != nil {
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
	return turns, sc.Err()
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

func antigravityCursorPath(conversationID string) string {
	sum := sha256.Sum256([]byte(conversationID))
	return filepath.Join(projects.GetShmemRoot(), "hook-state", "antigravity", hex.EncodeToString(sum[:16]))
}

// loadAntigravityCursor returns the step_index of the last turn saved for
// this conversation, or -1 when none has been.
func loadAntigravityCursor(conversationID string) int {
	if conversationID == "" {
		return -1
	}
	data, err := os.ReadFile(antigravityCursorPath(conversationID))
	if err != nil {
		return -1
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		return -1
	}
	return n
}

func saveAntigravityCursor(conversationID string, step int) {
	if conversationID == "" {
		return
	}
	path := antigravityCursorPath(conversationID)
	if os.MkdirAll(filepath.Dir(path), 0o700) != nil {
		return
	}
	_ = os.WriteFile(path, []byte(strconv.Itoa(step)+"\n"), 0o600)
}
