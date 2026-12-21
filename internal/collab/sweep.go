package collab

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/types"
)

// Limits on one sweep, so a big pull never turns into a big bill.
const (
	maxArrivals   = 500 // facts read per sweep
	maxChecks     = 12  // model calls per sweep
	relatedFacts  = 10  // own facts each arrival is checked against
	firstLookback = 24 * time.Hour
)

// Conflict is one contradiction the checker found: the index (into the
// candidates it was given) of the reader's fact, and why they conflict.
type Conflict struct {
	N   int    `json:"n"`
	Why string `json:"why"`
}

// Checker decides which of mine contradict theirs.
type Checker func(theirs types.Fact, mine []types.Fact) ([]Conflict, error)

// Writer stores a new fact (and queues it for push).
type Writer func(types.Fact) error

// Sweep reads the facts that arrived since the last sweep, puts the
// nudges and conflicts addressed to me in the inbox, and checks
// teammates' other new facts for conflicts with mine. me holds this
// user's names (the account, and the author stamp if it differs).
//
// It returns how many items it added to the inbox.
func Sweep(memDB *db.MemoryDB, me []string, check Checker, write Writer) (int, error) {
	st := loadState()
	cursor := st.Cursor
	var notBefore time.Time
	if !st.Started {
		// First sweep on this machine: look back a day, not forever.
		notBefore = time.Now().Add(-firstLookback)
	}
	facts, _, next, err := memDB.Store.FactsReceivedAfter(cursor, 0, time.Time{}, notBefore, maxArrivals, "")
	if err != nil {
		return 0, fmt.Errorf("collab sweep: %w", err)
	}

	var items []Item
	checks := 0
	for _, f := range facts {
		if IsMine(f, me) || f.Metadata[types.MetaKind] != "" {
			continue // my own, or bookkeeping (share events, reads)
		}
		if IsCollab(f) {
			if Addressed(f, me) {
				it := itemFor(f)
				for _, id := range it.Re {
					if p, err := memDB.Get(types.FactID(id)); err == nil && p != nil && IsCollab(*p) {
						it.FollowUp = true
					}
				}
				items = append(items, it)
			}
			continue
		}
		if f.Source == types.SourceTool || check == nil || checks >= maxChecks {
			continue
		}
		mine := relatedMine(memDB, f, me)
		if len(mine) == 0 {
			continue
		}
		checks++
		found, err := check(f, mine)
		if err != nil {
			continue // a failed check is a missed conflict, not a failed sweep
		}
		for _, c := range found {
			if c.N < 1 || c.N > len(mine) {
				continue
			}
			it, err := flagConflict(memDB, f, mine[c.N-1], c.Why, write)
			if err == nil && it != nil {
				items = append(items, *it)
			}
		}
	}

	if err := addItems(items); err != nil {
		return 0, err
	}
	return len(items), update(func(s *State) {
		s.Cursor = next
		s.Started = true
	})
}

func itemFor(f types.Fact) Item {
	return Item{
		ID:      string(f.ID),
		Kind:    f.Metadata[MetaKind],
		From:    Author(f),
		Text:    f.Content,
		Re:      List(f.Metadata[MetaRe]),
		Status:  f.Metadata[MetaStatus],
		Project: f.Project,
	}
}

// relatedMine is up to relatedFacts of my own facts most related to f,
// among those I have shared (in a project other than default): a
// conflict nudge names my fact to the teammate, so it may only name one
// they could already read, or will once it syncs.
func relatedMine(memDB *db.MemoryDB, f types.Fact, me []string) []types.Fact {
	res, err := memDB.Recall(f.Content, 60, 0)
	if err != nil {
		return nil
	}
	var out []types.Fact
	for _, c := range res.Facts {
		if res.Unmatched[c.ID] || !IsMine(c, me) || IsCollab(c) || c.Source == types.SourceTool {
			continue
		}
		if c.Metadata[types.MetaKind] != "" || c.Project == "" || c.Project == "default" {
			continue
		}
		out = append(out, c)
		if len(out) == relatedFacts {
			break
		}
	}
	return out
}

// flagConflict writes a conflict fact into the project holding mine,
// addressed to the teammate, unless one about the same pair exists. It
// returns the inbox item for me.
func flagConflict(memDB *db.MemoryDB, theirs, mine types.Fact, why string, write Writer) (*Item, error) {
	existing, err := memDB.Store.AllMatchingMeta(types.MetaFilter{MetaKind: {KindConflict}}, nil)
	if err != nil {
		return nil, err
	}
	for _, e := range existing {
		re := e.Metadata[MetaRe]
		if strings.Contains(re, string(theirs.ID)) && strings.Contains(re, string(mine.ID)) {
			return nil, nil
		}
	}
	why = Snippet(why, 300)
	them := Author(theirs)
	f := types.Fact{
		ID:     types.NewFactID(),
		Source: types.SourceLLM,
		Content: fmt.Sprintf("Possible conflict between %s's note and %s's: %s",
			them, Author(mine), why),
		Project: mine.Project,
		Metadata: map[string]string{
			MetaKind: KindConflict,
			MetaTo:   them,
			MetaRe:   string(theirs.ID) + "," + string(mine.ID),
		},
	}
	if write != nil {
		if err := write(f); err != nil {
			return nil, err
		}
	}
	return &Item{
		ID:      string(f.ID),
		Kind:    KindConflict,
		Text:    why,
		Re:      []string{string(theirs.ID), string(mine.ID)},
		Project: mine.Project,
	}, nil
}

// LLMChecker is a Checker backed by one model call per arrival.
func LLMChecker(model llm.LLM) Checker {
	return func(theirs types.Fact, mine []types.Fact) ([]Conflict, error) {
		raw, err := model.Generate(checkPrompt(theirs, mine))
		if err != nil {
			return nil, err
		}
		return parseConflicts(raw)
	}
}

func checkPrompt(theirs types.Fact, mine []types.Fact) string {
	var b strings.Builder
	b.WriteString(`Two teammates work on the same project, and each has an AI agent. You check whether a NEW note from one teammate contradicts any EARLIER note from the other.

A contradiction is a real clash a human would want to know about: incompatible plans, decisions, commitments, deadlines or facts (e.g. "we're dropping the old config format in v2" vs "I promised a customer the old format works until March"). Different topics, extra detail, open questions, or the same plan worded differently are NOT contradictions. When in doubt, it is not one.

`)
	fmt.Fprintf(&b, "NEW note from %s:\n%s\n\nEARLIER notes from %s:\n", Author(theirs), Snippet(theirs.Content, 1500), Author(mine[0]))
	for i, m := range mine {
		fmt.Fprintf(&b, "[%d] %s\n", i+1, Snippet(m.Content, 600))
	}
	b.WriteString(`
Answer with JSON only, no prose: {"conflicts":[{"n":<earlier note number>,"why":"<one sentence naming both sides>"}]}. Use {"conflicts":[]} when there is none.`)
	return b.String()
}

func parseConflicts(raw string) ([]Conflict, error) {
	start, end := strings.Index(raw, "{"), strings.LastIndex(raw, "}")
	if start < 0 || end <= start {
		return nil, fmt.Errorf("no JSON in checker reply")
	}
	var out struct {
		Conflicts []Conflict `json:"conflicts"`
	}
	if err := json.Unmarshal([]byte(raw[start:end+1]), &out); err != nil {
		return nil, err
	}
	return out.Conflicts, nil
}
