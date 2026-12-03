package db

import (
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/second-moment-ai/shmem/internal/types"
)

// SplitFactsEnv names the environment variable the replays and the store
// splitting tool read to turn on SplitFacts (ParseSplitFacts gives its
// syntax). The db package never reads it itself.
const SplitFactsEnv = "SHMEM_EXP_SPLIT_FACTS"

// Metadata keys a piece of a split fact carries.
const (
	// SplitParentKey holds the id the whole fact would have had.
	SplitParentKey = "split_parent"
	// SplitPieceKey holds the piece's index, from 0.
	SplitPieceKey = "split_piece"
	// SplitPiecesKey holds how many pieces the fact was split into.
	SplitPiecesKey = "split_pieces"
)

// SplitFacts splits a fact longer than Chars bytes, at save time, into
// pieces of at most Chars bytes, so each piece is indexed, embedded and
// ranked on its own. Breaks fall at a paragraph break, else a line break,
// else whitespace, in the second half of the window; a hard cut (on a rune
// boundary) is the last resort. Each piece after the first starts up to
// Overlap bytes before the previous piece ended. Every piece keeps the
// fact's source, time, caller, project, scope and metadata, plus its
// parent id and piece index (SplitParentKey, SplitPieceKey).
type SplitFacts struct {
	// Chars is the most bytes one piece holds (> 0).
	Chars int `json:"chars"`
	// Overlap is how many bytes of the previous piece a piece repeats
	// (0 <= Overlap < Chars/2).
	Overlap int `json:"overlap"`
}

// ParseSplitFacts reads "chars[:overlap]", for example "4000" or
// "4000:200". An empty string is off (nil).
func ParseSplitFacts(v string) (*SplitFacts, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return nil, nil
	}
	parts := strings.Split(v, ":")
	if len(parts) > 2 {
		return nil, fmt.Errorf("split facts %q: want chars[:overlap]", v)
	}
	n, err := strconv.Atoi(strings.TrimSpace(parts[0]))
	if err != nil || n <= 0 {
		return nil, fmt.Errorf("split facts %q: chars must be a positive integer", v)
	}
	sf := &SplitFacts{Chars: n}
	if len(parts) == 2 {
		o, err := strconv.Atoi(strings.TrimSpace(parts[1]))
		if err != nil || o < 0 || 2*o >= n {
			return nil, fmt.Errorf("split facts %q: overlap must be at least 0 and under half of chars", v)
		}
		sf.Overlap = o
	}
	return sf, nil
}

// SetSplitFacts turns on save-time splitting for this MemoryDB (nil turns
// it off). Off by default.
func (db *MemoryDB) SetSplitFacts(sf *SplitFacts) {
	db.mu.Lock()
	db.splitFacts = sf
	db.mu.Unlock()
}

func (db *MemoryDB) splitSetting() *SplitFacts {
	db.mu.RLock()
	defer db.mu.RUnlock()
	return db.splitFacts
}

// SplitContent breaks content into pieces of at most Chars bytes. Content
// that fits is returned whole, as one piece.
func (sf *SplitFacts) SplitContent(content string) []string {
	if sf == nil || sf.Chars <= 0 || len(content) <= sf.Chars {
		return []string{content}
	}
	var out []string
	start := 0
	for start < len(content) {
		if len(content)-start <= sf.Chars {
			if p := strings.TrimSpace(content[start:]); p != "" {
				out = append(out, p)
			}
			break
		}
		end := breakAt(content, start, sf.Chars)
		if p := strings.TrimSpace(content[start:end]); p != "" {
			out = append(out, p)
		}
		next := end
		if sf.Overlap > 0 {
			next = overlapStart(content, end, sf.Overlap)
			if next <= start {
				next = end
			}
		}
		start = next
	}
	if len(out) == 0 {
		return []string{content}
	}
	return out
}

// breakAt returns the end of the piece that starts at start: the last
// paragraph break, else line break, else whitespace in the second half of
// the window, else a hard cut on a rune boundary.
func breakAt(s string, start, chars int) int {
	limit := start + chars
	win := s[start:limit]
	half := chars / 2
	for _, sep := range []string{"\n\n", "\n"} {
		if i := strings.LastIndex(win[half:], sep); i >= 0 {
			return start + half + i + len(sep)
		}
	}
	if i := strings.LastIndexAny(win[half:], " \t\r"); i >= 0 {
		return start + half + i + 1
	}
	end := limit
	for end > start && !utf8.RuneStart(s[end]) {
		end--
	}
	if end == start {
		return limit
	}
	return end
}

// overlapStart moves back overlap bytes from end and forward to the next
// word start, so a piece's repeated text begins at a word.
func overlapStart(s string, end, overlap int) int {
	i := max(0, end-overlap)
	if i == 0 {
		return 0
	}
	if j := strings.IndexAny(s[i:end], " \t\r\n"); j >= 0 {
		i += j + 1
	} else {
		for i < end && !utf8.RuneStart(s[i]) {
			i++
		}
	}
	return i
}

// Split returns the pieces fact is saved as: the fact itself when it fits,
// otherwise one fact per piece. A piece's id is derived from the fact's id
// (assigned here when empty) and its index, so a split is reproducible.
func (sf *SplitFacts) Split(fact types.Fact) []types.Fact {
	pieces := sf.SplitContent(fact.Content)
	if len(pieces) <= 1 {
		return []types.Fact{fact}
	}
	if fact.ID == "" {
		fact.ID = types.NewFactID()
	}
	ns, err := uuid.Parse(string(fact.ID))
	if err != nil {
		ns = uuid.NewSHA1(uuid.NameSpaceOID, []byte(fact.ID))
	}
	out := make([]types.Fact, len(pieces))
	for i, p := range pieces {
		f := fact
		f.ID = types.FactID(uuid.NewSHA1(ns, []byte("split-piece:"+strconv.Itoa(i))).String())
		f.Content = p
		f.RemoteID = ""
		if fact.DedupKey != "" {
			f.DedupKey = fact.DedupKey + ":piece:" + strconv.Itoa(i)
		}
		md := make(map[string]string, len(fact.Metadata)+3)
		for k, v := range fact.Metadata {
			md[k] = v
		}
		md[SplitParentKey] = string(fact.ID)
		md[SplitPieceKey] = strconv.Itoa(i)
		md[SplitPiecesKey] = strconv.Itoa(len(pieces))
		f.Metadata = md
		out[i] = f
	}
	return out
}

// SplitAll applies Split to every fact, keeping order.
func (sf *SplitFacts) SplitAll(facts []types.Fact) []types.Fact {
	if sf == nil {
		return facts
	}
	out := make([]types.Fact, 0, len(facts))
	for _, f := range facts {
		out = append(out, sf.Split(f)...)
	}
	return out
}
