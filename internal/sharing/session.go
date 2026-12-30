package sharing

import (
	"slices"
	"time"
	"unicode/utf8"

	"github.com/second-moment-ai/shmem/internal/readfact"
	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/types"
)

// Bounds on a session read: facts per side, and characters per fact (a
// tool call's output can be megabytes; the fact's own page has it whole).
const (
	SessionDefaultLimit = 10
	SessionMaxLimit     = 50
	sessionFactChars    = 4000
)

// Whose view of a session it is (SessionView.Scope).
const (
	SessionOwn    = "own"    // the reader's own session, private facts included
	SessionShared = "shared" // only what one shared project holds of it
)

// Sides of a session read (SessionQuery.Side).
const (
	SessionBefore = "before"
	SessionAfter  = "after"
)

// SessionFact is one fact of a session as a reader sees it.
type SessionFact struct {
	ID string `json:"id"`
	// Speaker is whose words these are (types.Speaker): user, llm, tool…
	Speaker string `json:"speaker"`
	// Narrated marks shmem's paraphrase, not anyone's own words.
	Narrated bool `json:"narrated,omitempty"`
	// Distilled marks a fact written from others, for its owner only: what
	// a teammate's fact was made from is never reported.
	Distilled bool      `json:"distilled,omitempty"`
	Created   time.Time `json:"created,omitzero"`
	Content   string    `json:"content"`
	// Truncated says Content was cut; the fact opened by id has it all.
	Truncated bool `json:"truncated,omitempty"`
}

// SessionView is the session around one fact, oldest first on each side.
// Before and After are both empty when the fact came from no session.
type SessionView struct {
	Kind string `json:"kind"` // always "session"
	// Fact is the fact asked about, which Before and After surround.
	Fact  SessionFact `json:"fact"`
	Scope string      `json:"scope"`
	// Project is the shared project the view is limited to, when Scope is
	// shared. Pass it back to read further along the same view.
	Project    string        `json:"project,omitempty"`
	Before     []SessionFact `json:"before"`
	After      []SessionFact `json:"after"`
	MoreBefore bool          `json:"more_before"`
	MoreAfter  bool          `json:"more_after"`
}

// SessionQuery says how much of a session to read, and as whom.
type SessionQuery struct {
	Side  string // SessionBefore or SessionAfter; both when empty
	Limit int    // facts per side; SessionDefaultLimit when not positive
	// SharedProject reads as someone the project (its owner's name for
	// it) is shared with: only its members, none of the owner's reads.
	// Empty reads as the store's owner.
	SharedProject string
}

// SessionAround reads the session around f in s, the store of the account
// f was captured in, around f's place in it.
func SessionAround(s *store.FactStore, f types.Fact, at SessionPlace, q SessionQuery) (SessionView, error) {
	limit := q.Limit
	if limit <= 0 {
		limit = SessionDefaultLimit
	}
	limit = min(limit, SessionMaxLimit)
	v := SessionView{Kind: "session", Scope: SessionOwn, Before: []SessionFact{}, After: []SessionFact{}}
	view := func(n types.Fact) SessionFact {
		out := sessionFact(n)
		out.Distilled = n.Metadata["distilled_from"] != "" && n.Metadata[MetaEditedFrom] == "" && n.Metadata[redactedByKey] == ""
		return out
	}
	keep := func(n types.Fact) bool {
		// The owner sees what happened, not the copies sharing made of it,
		// which sit in the session beside their originals.
		return n.ID != f.ID && n.Metadata[redactedByKey] == "" && n.Metadata[MetaEditedFrom] == ""
	}
	if q.SharedProject != "" {
		v.Scope = SessionShared
		view = sessionFact
		keep = func(n types.Fact) bool { return n.ID != f.ID && readfact.Shareable(n.Metadata) }
	}
	v.Fact = view(f)
	read := func(after bool) ([]SessionFact, bool, error) {
		facts, more, _, err := s.SessionPage(at.At, after, at.Follows && !after, limit, q.SharedProject, keep)
		out := make([]SessionFact, len(facts))
		for i, n := range facts {
			out[i] = view(n)
		}
		return out, more, err
	}
	var err error
	if q.Side != SessionAfter {
		if v.Before, v.MoreBefore, err = read(false); err != nil {
			return SessionView{}, err
		}
	}
	if q.Side != SessionBefore {
		if v.After, v.MoreAfter, err = read(true); err != nil {
			return SessionView{}, err
		}
	}
	return v, nil
}

// Fit cuts the longest facts of v down until their text totals at most
// chars, marking each one cut Truncated. Short facts stay whole.
func (v *SessionView) Fit(chars int) {
	facts := []*SessionFact{&v.Fact}
	for _, side := range [][]SessionFact{v.Before, v.After} {
		for i := range side {
			facts = append(facts, &side[i])
		}
	}
	slices.SortStableFunc(facts, func(a, b *SessionFact) int {
		return utf8.RuneCountInString(a.Content) - utf8.RuneCountInString(b.Content)
	})
	for i, f := range facts { // shortest first: what one leaves over goes to the rest
		r, share := []rune(f.Content), chars/(len(facts)-i)
		if len(r) > share {
			r, f.Truncated = r[:share], true
			f.Content = string(r)
		}
		chars -= len(r)
	}
}

func sessionFact(f types.Fact) SessionFact {
	out := SessionFact{ID: string(f.ID), Speaker: string(types.Speaker(f)), Narrated: types.IsNarrated(f), Created: f.Timestamp, Content: f.Content}
	if r := []rune(f.Content); len(r) > sessionFactChars {
		out.Content, out.Truncated = string(r[:sessionFactChars]), true
	}
	return out
}

// SessionPlace is where a fact sits in its session: at the fact At, in its
// stead, or with Follows set, right after it.
type SessionPlace struct {
	At      types.FactID
	Follows bool
}

// SessionPlaceOf is the place of f, one of this root's own facts: its own,
// or for a copy a share made (an edit, a redaction, a narrated line), its
// original's, so the copy is read in the original's place rather than
// beside it.
func (p Publisher) SessionPlaceOf(s *store.FactStore, f types.Fact) SessionPlace {
	at := f
	for range 4 { // a copy of a copy; bounded in case of a loop
		from := at.Metadata[MetaNarratedFrom]
		if from == "" {
			from = p.EditedFrom(at)
		}
		if from == string(at.ID) {
			break
		}
		orig, err := s.Get(types.FactID(from))
		if err != nil || orig == nil {
			break // deleted since: the copy's own place, if it has one
		}
		at = *orig
	}
	return ownPlace(s, at)
}

// SharedSessionPlaceOf is SessionPlaceOf for a fact read by someone it was
// shared with, from its sharer's store s. A copy keeps its original's
// session and time, so it marks its own place; an edited copy from before
// edits did takes its original's. Which fact that is, or that there is
// one, is never reported.
func SharedSessionPlaceOf(s *store.FactStore, f types.Fact) SessionPlace {
	if from := f.Metadata[MetaEditedFrom]; from != "" && f.Metadata["session_id"] == "" {
		if orig, err := s.Get(types.FactID(from)); err == nil && orig != nil {
			return ownPlace(s, *orig)
		}
	}
	return ownPlace(s, f)
}

// ownPlace is the place of a fact that stands for itself. One written from
// others before such facts carried a session follows the last of its
// sources, when they share one.
func ownPlace(s *store.FactStore, f types.Fact) SessionPlace {
	if df := f.Metadata["distilled_from"]; df != "" && f.Metadata["session_id"] == "" {
		var ids []types.FactID
		for _, id := range splitFactIDs(df) {
			ids = append(ids, types.FactID(id))
		}
		if srcs, err := s.GetMany(ids); err == nil && CommonSession(srcs) != "" {
			return SessionPlace{At: LastInSession(srcs).ID, Follows: true}
		}
	}
	return SessionPlace{At: f.ID}
}

// CommonSession is the one session facts were captured in, or "" when they
// come from several or none. A fact with no session doesn't count against
// the others.
func CommonSession(facts []types.Fact) string {
	session := ""
	for _, f := range facts {
		switch id := f.Metadata["session_id"]; {
		case id == "" || id == session:
		case session == "":
			session = id
		default:
			return ""
		}
	}
	return session
}

// LastInSession is the latest of facts that has a session, or the zero
// fact.
func LastInSession(facts []types.Fact) types.Fact {
	var last types.Fact
	for _, f := range facts {
		if f.Metadata["session_id"] != "" && !f.Timestamp.Before(last.Timestamp) {
			last = f
		}
	}
	return last
}
