package dashboard

import (
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/second-moment-ai/shmem/internal/sharing"
	"github.com/second-moment-ai/shmem/internal/types"
)

// History: a space read back as what it holds, one moment per share. A
// replay of a whole history against share rules places hundreds of
// shares at once; the space log lists them as events, which is the
// record but not something to read. Here each share is a moment, dated
// by its facts (when the work happened, not when it was shared), with
// only the facts still in the space: a later unshare removes facts from
// the moment, and a moment with none left is gone.

// historySpan is one share reconstructed from the space's log: the facts
// it placed that no later event removed.
type historySpan struct {
	Share sharing.LogEntry
	// IDs is what remains, in the order the share placed them.
	IDs []string
	// Moved: a fact this share placed was placed again by a later
	// share (whether or not it was unshared in between), so the span the
	// server has on record reaches past this moment.
	Moved bool
}

// Key names a share uniquely within a space: its head fact and when it
// was shared. The head alone isn't enough, since a later share can start
// with the same fact.
func (sp *historySpan) Key() string {
	head := sp.Share.FactID
	if head == "" && len(sp.Share.FactIDs) > 0 {
		head = sp.Share.FactIDs[0]
	}
	return head + "@" + sp.Share.When.UTC().Format(time.RFC3339Nano)
}

// reconstructMoments replays a space's share log, oldest first, into its
// standing shares. The log may come in any order (share_log is newest
// first); events in other spaces are ignored. A fact belongs to the
// share that placed it last; an unshare removes the facts it names from
// whichever share holds them. Shares with nothing left are dropped. The
// result is in log order, oldest share first.
func reconstructMoments(log []sharing.LogEntry, space string) []*historySpan {
	events := make([]sharing.LogEntry, 0, len(log))
	for _, e := range log {
		if e.Target == space && (e.Event == "share" || e.Event == "unshare") {
			events = append(events, e)
		}
	}
	// Oldest first. share_log is newest first, so reversing before the
	// stable sort keeps events with the same timestamp in the order
	// they happened.
	for i, j := 0, len(events)-1; i < j; i, j = i+1, j-1 {
		events[i], events[j] = events[j], events[i]
	}
	sort.SliceStable(events, func(i, j int) bool { return events[i].When.Before(events[j].When) })

	var spans []*historySpan
	holder := map[string]*historySpan{}
	placedBy := map[string][]*historySpan{} // every share that ever placed a fact
	remove := func(sp *historySpan, id string) {
		for i, x := range sp.IDs {
			if x == id {
				sp.IDs = append(sp.IDs[:i:i], sp.IDs[i+1:]...)
				return
			}
		}
	}
	for _, e := range events {
		ids := e.FactIDs
		if len(ids) == 0 && e.FactID != "" {
			ids = []string{e.FactID}
		}
		switch e.Event {
		case "share":
			sp := &historySpan{Share: e}
			for _, id := range dedupe(ids) {
				if prev := holder[id]; prev != nil {
					remove(prev, id)
				}
				for _, prev := range placedBy[id] {
					prev.Moved = true
				}
				placedBy[id] = append(placedBy[id], sp)
				holder[id] = sp
				sp.IDs = append(sp.IDs, id)
			}
			spans = append(spans, sp)
		case "unshare":
			for _, id := range ids {
				if sp := holder[id]; sp != nil {
					remove(sp, id)
					delete(holder, id)
				}
			}
		}
	}
	out := spans[:0]
	for _, sp := range spans {
		if len(sp.IDs) > 0 {
			out = append(out, sp)
		}
	}
	return out
}

// historyFact is one fact of a moment, as this machine holds it.
type historyFact struct {
	ID        string `json:"id"`
	Content   string `json:"content"`
	Source    string `json:"source"`
	Timestamp string `json:"timestamp"`
}

// historyMoment is one share as the History view shows it.
type historyMoment struct {
	// ID names the share (historySpan.Key): what /api/history/unshare
	// takes. Head is the share's first fact.
	ID       string `json:"id"`
	Head     string `json:"head"`
	Title    string `json:"title"`
	SharedAt string `json:"shared_at"`
	Actor    string `json:"actor,omitempty"`
	// Own: the dashboard's user made this share, so it can be unshared
	// here. SharedBy names the teammate otherwise.
	Own      bool   `json:"own"`
	SharedBy string `json:"shared_by,omitempty"`
	// Start and End span the facts' own timestamps. When this machine
	// holds none of them they fall back to the share time, and
	// DatedByShare says so.
	Start        string        `json:"start"`
	End          string        `json:"end"`
	DatedByShare bool          `json:"dated_by_share,omitempty"`
	FactIDs      []string      `json:"fact_ids"`
	Facts        []historyFact `json:"facts"`
	// Missing counts the facts still in the space that this machine
	// doesn't hold (yet): they arrive with sync.
	Missing int `json:"missing,omitempty"`
}

// momentsOf joins standing shares to the facts this machine holds, and
// orders them by when their facts happened, oldest first.
func momentsOf(spans []*historySpan, lookup func(id string) (types.Fact, bool)) []historyMoment {
	out := make([]historyMoment, 0, len(spans))
	for _, sp := range spans {
		m := historyMoment{
			ID: sp.Key(), Head: sp.Share.FactID, SharedAt: sp.Share.When.UTC().Format(time.RFC3339),
			Actor: sp.Share.Actor, Own: isOwnPerson(sp.Share.Person),
			FactIDs: sp.IDs, Facts: []historyFact{},
		}
		if m.Head == "" {
			m.Head = sp.IDs[0]
		}
		if !m.Own {
			m.SharedBy = personName(sp.Share.Person)
		}
		var facts []types.Fact
		for _, id := range sp.IDs {
			if f, ok := lookup(id); ok {
				facts = append(facts, f)
			} else {
				m.Missing++
			}
		}
		sort.SliceStable(facts, func(i, j int) bool { return facts[i].Timestamp.Before(facts[j].Timestamp) })
		start, end := sp.Share.When, sp.Share.When
		if len(facts) > 0 {
			start, end = facts[0].Timestamp, facts[len(facts)-1].Timestamp
			m.Title = sharing.ShareTitle(facts)
		} else {
			m.DatedByShare = true
		}
		if sp.Share.Title != "" {
			// Your own share of a nomination: its headline, as the
			// Sharing tab showed it when you approved it.
			m.Title = sp.Share.Title
		}
		if m.Title == "" && sp.Share.Snippet != "(retracted)" {
			m.Title = sp.Share.Snippet
		}
		m.Start, m.End = start.UTC().Format(time.RFC3339), end.UTC().Format(time.RFC3339)
		for i, f := range facts {
			content := f.Content
			if _, body, ok := sharing.NarrationHeadline(f); ok && i == 0 {
				// The headline is the moment's title, shown above.
				content = body
			}
			m.Facts = append(m.Facts, historyFact{
				ID: string(f.ID), Content: content, Source: string(f.Source),
				Timestamp: f.Timestamp.UTC().Format(time.RFC3339),
			})
		}
		out = append(out, m)
	}
	// RFC 3339 in UTC sorts as text; the share time breaks ties.
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Start != out[j].Start {
			return out[i].Start < out[j].Start
		}
		return out[i].SharedAt < out[j].SharedAt
	})
	return out
}

// handleHistory serves GET /api/history[?space=<target>]: the spaces the
// user shares into, and one space's standing shares as moments (the
// first space holding any when none is named).
func (s *Server) handleHistory(w http.ResponseWriter, r *http.Request) {
	var st shareStatus
	if err := shareCall(r, "share_status", nil, &st); err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	// Shared counts a space's standing shares: its moments, give or take
	// a share a later one overlapped.
	type spaceJSON struct {
		Name   string `json:"name"`
		Shared int    `json:"shared"`
	}
	spaces := []spaceJSON{}
	space := r.URL.Query().Get("space")
	for _, sp := range st.Spaces {
		spaces = append(spaces, spaceJSON{Name: sp.Target, Shared: sp.Shared})
		if space == "" && sp.Shared > 0 {
			space = sp.Target // the first space holding anything
		}
	}
	if space == "" && len(spaces) > 0 {
		space = spaces[0].Name
	}
	moments := []historyMoment{}
	if space != "" {
		log, err := shareLog(r, space, false)
		if err != nil {
			writeError(w, http.StatusBadGateway, err.Error())
			return
		}
		lookup := func(string) (types.Fact, bool) { return types.Fact{}, false }
		if memDB, closeMemDB, err := s.openMemDB(); err == nil {
			defer closeMemDB()
			lookup = func(id string) (types.Fact, bool) {
				f, err := memDB.Store.Get(types.FactID(id))
				if err != nil || f == nil {
					return types.Fact{}, false
				}
				return *f, true
			}
		}
		moments = momentsOf(reconstructMoments(log, space), lookup)
	}
	writeJSON(w, map[string]any{"spaces": spaces, "space": space, "moments": moments})
}

// handleHistoryUnshare serves POST /api/history/unshare {space, id}:
// pull one of the user's own moments back out of the space, through the
// same unshare_facts every other surface calls. The moment is found
// again from the server's log rather than trusted from the page.
func (s *Server) handleHistoryUnshare(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST required", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Space string `json:"space"`
		ID    string `json:"id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Space == "" || req.ID == "" {
		http.Error(w, "space and id required", http.StatusBadRequest)
		return
	}
	find := func() (*historySpan, error) {
		log, err := shareLog(r, req.Space, false)
		if err != nil {
			return nil, err
		}
		var found *historySpan
		for _, sp := range reconstructMoments(log, req.Space) {
			if sp.Key() == req.ID {
				if found != nil {
					return nil, errAmbiguousMoment
				}
				found = sp
			}
		}
		return found, nil
	}
	sp, err := find()
	if errors.Is(err, errAmbiguousMoment) {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	if sp == nil {
		writeError(w, http.StatusNotFound, "nothing of that share is left in "+req.Space)
		return
	}
	if !isOwnPerson(sp.Share.Person) {
		writeError(w, http.StatusForbidden, "only "+personName(sp.Share.Person)+", who shared it, can unshare it here")
		return
	}
	want := len(sp.IDs)
	if !sp.Moved {
		// One retraction for the whole span: unsharing a span member
		// retracts what is left of its span in that space.
		if err := shareCall(r, "unshare_facts", map[string]any{"fact_id": sp.IDs[0], "from": req.Space}, nil); err != nil && !notPlaced(err) {
			writeError(w, http.StatusBadGateway, err.Error())
			return
		}
		// The server knows a span from its ledger; a share it holds no
		// record of retracts only the named fact, so look again.
		if sp, err = find(); err != nil {
			writeError(w, http.StatusBadGateway, err.Error())
			return
		}
	}
	if sp != nil {
		// What is left goes fact by fact, so a fact a later share placed
		// again stays with that share.
		for _, id := range sp.IDs {
			if err := shareCall(r, "unshare_facts", map[string]any{"fact_id": id, "from": req.Space, "only_this": true}, nil); err != nil && !notPlaced(err) {
				writeError(w, http.StatusBadGateway, err.Error())
				return
			}
		}
	}
	writeJSON(w, map[string]any{"unshared": want, "from": req.Space})
}

var errAmbiguousMoment = errors.New("two shares match that moment; unshare its facts from the CLI (shmem unshare --only)")

// notPlaced reports an unshare_facts refusal because the fact is no
// longer in the space: someone else retracted it (in a space you write
// to but don't own, the log here doesn't carry their unshare). That fact
// is already where the user wants it.
func notPlaced(err error) bool {
	msg := err.Error()
	return strings.Contains(msg, "is not currently shared anywhere") || strings.Contains(msg, " is not in ")
}
