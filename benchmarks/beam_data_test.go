package benchmarks

// BEAM ("Beyond a Million Tokens", Tavakoli et al., ICLR 2026) dataset
// loading, shared by the harnesses that read it.
//
// Dataset: the HuggingFace parquet (Mohammadta/BEAM, CC BY-SA 4.0) exported
// by scripts/export-beam.py to one JSONL file per size bucket, one line per
// conversation with its batches of turns and its probing questions.
//
// Timestamps. BEAM dates a conversation per BATCH, not per turn: the first
// turn of each batch carries a time_anchor ("March-15-2024") and the rest
// carry none. Every turn here gets its batch's anchor, stepped by one second
// per turn in transcript order, so a chronological sort reproduces the
// transcript without inventing dates. A batch is also a session
// (session_id), since that is what a batch is in BEAM's generation.

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/types"
)

type beamTurn struct {
	Role       string `json:"role"`
	Content    string `json:"content"`
	TimeAnchor string `json:"time_anchor"`
	ID         int    `json:"id"`
	Index      string `json:"index"`
}

type beamQuestion struct {
	Type     string   `json:"type"`
	Question string   `json:"question"`
	Rubric   []string `json:"rubric"`
	// SourceChatIDs is the question's evidence label as exported: a list
	// of turn ids (possibly nested), a map of role -> ids, or null.
	// SourceChatIDsFlat is every id in it. Both are absent from exports
	// made before the labels were kept.
	SourceChatIDs     json.RawMessage `json:"source_chat_ids,omitempty"`
	SourceChatIDsFlat []int           `json:"source_chat_ids_flat,omitempty"`
}

type beamConversation struct {
	ConversationID string         `json:"conversation_id"`
	Bucket         string         `json:"bucket"`
	Batches        [][]beamTurn   `json:"batches"`
	Questions      []beamQuestion `json:"questions"`
}

// beamAnchorLayouts are the date spellings seen in time_anchor. The
// dataset uses "March-15-2024"; the others are tolerated, not observed.
var beamAnchorLayouts = []string{"January-2-2006", "January 2, 2006", "2006-01-02", "January-02-2006"}

func parseBeamAnchor(s string) (time.Time, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, false
	}
	for _, layout := range beamAnchorLayouts {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}

// beamFallbackAnchor is the date used for a conversation whose first batch
// carries no parseable anchor. BEAM conversations are set in 2024; the
// value only matters if the dataset shape changes.
var beamFallbackAnchor = time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)

// beamFacts turns a conversation into facts with forward-filled batch
// anchors. Each fact's metadata carries the turn's chat id (chat_id), which
// is what the questions' evidence labels name. It returns the facts, the
// last anchor seen, and how many turns used the fallback date.
func beamFacts(conv beamConversation, project string) ([]types.Fact, time.Time, int) {
	var facts []types.Fact
	var anchor time.Time
	haveAnchor := false
	fallbackTurns := 0
	for bi, batch := range conv.Batches {
		// The batch's anchor is whichever turn in it carries one; in the
		// data that is the first turn.
		for _, t := range batch {
			if ts, ok := parseBeamAnchor(t.TimeAnchor); ok {
				anchor = ts
				haveAnchor = true
				break
			}
		}
		base := anchor
		if !haveAnchor {
			base = beamFallbackAnchor
		}
		sessionID := fmt.Sprintf("batch-%d", bi)
		for ti, t := range batch {
			if strings.TrimSpace(t.Content) == "" {
				continue
			}
			if !haveAnchor {
				fallbackTurns++
			}
			source := types.SourceUser
			if t.Role == "assistant" {
				source = types.SourceLLM
			}
			facts = append(facts, types.Fact{
				Content:   fmt.Sprintf("[%s] %s", t.Role, t.Content),
				Source:    source,
				Timestamp: base.Add(time.Duration(ti) * time.Second),
				Project:   project,
				Metadata: map[string]string{
					"session_id": sessionID,
					"turn_idx":   strconv.Itoa(ti),
					"chat_id":    strconv.Itoa(t.ID),
					"project":    project,
				},
			})
		}
	}
	if !haveAnchor {
		anchor = beamFallbackAnchor
	}
	return facts, anchor, fallbackTurns
}

// beamLastAnchor is the "now" a conversation's questions are asked at: the
// latest batch anchor plus one day, so "today" is after the last turn.
func beamLastAnchor(conv beamConversation) time.Time {
	var last time.Time
	for _, batch := range conv.Batches {
		for _, t := range batch {
			if ts, ok := parseBeamAnchor(t.TimeAnchor); ok && ts.After(last) {
				last = ts
			}
		}
	}
	if last.IsZero() {
		last = beamFallbackAnchor
	}
	return last.Add(24 * time.Hour)
}

// loadBEAMFile reads one exported bucket file and returns its
// conversations and the file's sha256.
func loadBEAMFile(t *testing.T, file string) ([]beamConversation, string) {
	t.Helper()
	f, err := os.Open(file)
	if err != nil {
		t.Fatalf("open BEAM file: %v", err)
	}
	defer f.Close()

	h := sha256.New()
	dec := json.NewDecoder(bufio.NewReaderSize(io.TeeReader(f, h), 1<<20))
	var convs []beamConversation
	for {
		var c beamConversation
		if err := dec.Decode(&c); err == io.EOF {
			break
		} else if err != nil {
			t.Fatalf("parse %s: %v", file, err)
		}
		convs = append(convs, c)
	}
	return convs, hex.EncodeToString(h.Sum(nil))
}
