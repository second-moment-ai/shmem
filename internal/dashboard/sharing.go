package dashboard

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/second-moment-ai/shmem/internal/shareclient"
	"github.com/second-moment-ai/shmem/internal/sharestatus"
	"github.com/second-moment-ai/shmem/internal/sharing"
	"github.com/second-moment-ai/shmem/internal/staging"
	"github.com/second-moment-ai/shmem/internal/types"
)

// Sharing surface: nominations awaiting a decision, actively-shared
// facts, the space log, the audit log, and a space's history
// (history.go). Sharing runs on the user's shmem server, in their
// account, so these views are the server's sharing tools (share_status,
// share_log) and discard is the same discard_nomination an agent or the
// CLI calls: a decision made on any surface is identical.

func (s *Server) registerSharingRoutes() {
	s.mux.HandleFunc("/api/staging", s.gatedShare(s.handleStaging))
	s.mux.HandleFunc("/api/staging/preview", s.gatedShare(s.handleStagingPreview))
	s.mux.HandleFunc("/api/staging/accept", s.gatedShare(s.handleStagingAccept))
	s.mux.HandleFunc("/api/staging/discard", s.gatedShare(s.handleStagingDiscard))
	s.mux.HandleFunc("/api/staging/forget", s.gatedShare(s.handleStagingForget))
	s.mux.HandleFunc("/api/memories", s.gatedShare(s.handleMemories))
	s.mux.HandleFunc("/api/shares", s.gatedShare(s.handleShares))
	s.mux.HandleFunc("/api/spacelog", s.gatedShare(s.handleSpaceLog))
	s.mux.HandleFunc("/api/history", s.gatedShare(s.handleHistory))
	s.mux.HandleFunc("/api/history/unshare", s.gatedShare(s.handleHistoryUnshare))
	// Not gated: a distilled fact's own sources resolve without a server.
	s.mux.HandleFunc("/api/shares/sources", s.handleShareSources)
}

// shareSession is the dashboard's one session to the server, kept open
// across requests: opening one costs several times a sharing call.
var shareSession shareclient.Session

// callShareTool calls a sharing tool over shareSession; tests answer for
// the server.
var callShareTool = shareSession.Call

// CloseSharing closes the dashboard's session to the server, for a
// dashboard shutting down: the server keeps an idle session until it
// is told to drop it.
func CloseSharing() { _ = shareSession.Close() }

// shareCallBudget bounds one server call behind a sharing view.
const shareCallBudget = 15 * time.Second

// gatedShare refuses a sharing route with no server to share through.
func (s *Server) gatedShare(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, ok := shareclient.Remote(); !ok {
			writeError(w, http.StatusForbidden, staging.ErrNoServer.Error())
			return
		}
		h(w, r)
	}
}

// shareCall calls a sharing tool, decoding its JSON text into dst.
func shareCall(r *http.Request, tool string, args map[string]any, dst any) error {
	ctx, cancel := context.WithTimeout(r.Context(), shareCallBudget)
	defer cancel()
	out, err := callShareTool(ctx, tool, args, nil)
	if err != nil {
		msg := err.Error()
		if i := strings.Index(msg, " returned error: "); i >= 0 {
			msg = msg[i+len(" returned error: "):]
		}
		return errors.New(msg)
	}
	if dst == nil {
		return nil
	}
	return json.Unmarshal([]byte(out), dst)
}

// shareStatus is share_status' response.
type shareStatus struct {
	sharestatus.Summary
	Rules         []staging.Rule `json:"rules"`
	DefaultTarget string         `json:"default_target"`
}

func (s *Server) handleStaging(w http.ResponseWriter, r *http.Request) {
	var st shareStatus
	if err := shareCall(r, "share_status", nil, &st); err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	items := st.Nominations
	if items == nil {
		items = []staging.Item{}
	}
	auto := st.AutoShared
	if auto == nil {
		auto = []staging.Item{}
	}
	writeJSON(w, map[string]any{
		"items": items, "pending_count": len(items),
		"auto_shared": auto, "rules": st.Rules, "auto_projects": st.AutoProjects,
		// Where a nomination with no target of its own is shared.
		"default_target": st.DefaultTarget,
	})
}

// nominationPreview is what sharing a staged nomination would publish:
// share_show's answer for a nomination id, the same read `shmem share
// show <n-id>` prints. Facts carry the text as it ships (tool calls
// collapsed, share filters applied, paths scrubbed; for a narration or
// redaction, the minted facts rather than their sources), so the card
// shows a reviewer the share itself, not what it was made from.
type nominationPreview struct {
	ID          string        `json:"id"`
	Status      string        `json:"status"`
	Distilled   bool          `json:"distilled"`
	NarratedWhy string        `json:"narrated_why,omitempty"`
	SourceCount int           `json:"source_count"`
	Facts       []previewFact `json:"facts"`
	// Dropped are the facts a drop rule would block from shipping.
	Dropped []string `json:"dropped"`
}

// previewFact is one fact a nomination would ship, as it ships.
type previewFact struct {
	ID      string `json:"id"`
	Content string `json:"content"`
	// Source is user, llm or tool, and Call whether the fact is a tool
	// call as sharing decides it, so the card can show a call as one. An
	// older server sends neither.
	Source string `json:"source,omitempty"`
	Call   *bool  `json:"call,omitempty"`
}

// handleStagingPreview serves GET /api/staging/preview?id=<n-id>.
func (s *Server) handleStagingPreview(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("id")
	// share_show reads any other id as a fact's, which is another view.
	if !strings.HasPrefix(id, "n-") {
		http.Error(w, "nomination id required", http.StatusBadRequest)
		return
	}
	var shown struct {
		Kind string `json:"kind"`
		nominationPreview
	}
	// The facts come whole whatever the limit; it only bounds the joined
	// body share_show also returns, which this view doesn't use.
	if err := shareCall(r, "share_show", map[string]any{"fact_id": id, "limit": 1}, &shown); err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	if shown.Kind != "nomination" {
		writeError(w, http.StatusBadGateway, "your shmem server did not return a nomination preview for "+id)
		return
	}
	p := shown.nominationPreview
	if p.Facts == nil {
		p.Facts = []previewFact{}
	}
	if p.Dropped == nil {
		p.Dropped = []string{}
	}
	writeJSON(w, p)
}

// shareLog fetches the share history (with private judgments when
// private is set).
func shareLog(r *http.Request, project string, private bool) ([]sharing.LogEntry, error) {
	args := map[string]any{}
	if project != "" {
		args["project"] = project
	}
	if private {
		args["include_private"] = true
	}
	var got struct {
		Log []sharing.LogEntry `json:"log"`
	}
	err := shareCall(r, "share_log", args, &got)
	return got.Log, err
}

// handleSpaceLog renders the audience-visible log of a space: its share
// and unshare events, titles joined to the live facts by the server.
func (s *Server) handleSpaceLog(w http.ResponseWriter, r *http.Request) {
	var st shareStatus
	if err := shareCall(r, "share_status", nil, &st); err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	space := r.URL.Query().Get("space")
	if space == "" {
		// The frontend passes no space: the user's default target.
		space = st.DefaultTarget
	}
	held, placed := 0, 0
	for _, sp := range st.Spaces {
		if sp.Target == space {
			held, placed = sp.Shared, sp.SharedFacts
		}
	}
	log, err := shareLog(r, space, false)
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	type spaceEvent struct {
		When   string `json:"when"`
		Actor  string `json:"actor"`
		Event  string `json:"event"`
		FactID string `json:"fact_id"`
		Count  string `json:"count,omitempty"`
		Title  string `json:"title"` // your nomination's title, else joined from the live fact; "(retracted)" when gone
	}
	events := []spaceEvent{}
	for _, e := range log {
		events = append(events, spaceEvent{
			When: e.When.Local().Format("2006-01-02 15:04"), Actor: e.Actor,
			Event: e.Event, FactID: e.FactID, Count: e.Count, Title: e.Heading(),
		})
	}
	// memories counts standing shares (a span once), facts what they
	// placed: the log's Placed column.
	writeJSON(w, map[string]any{"space": space, "memories": held, "facts": placed, "events": events})
}

func (s *Server) handleStagingAccept(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST required", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ID == "" {
		http.Error(w, "id required", http.StatusBadRequest)
		return
	}
	// Drafts model: nominations ARE draft memories now; there is
	// nothing to accept. Point callers at the share verb.
	writeError(w, http.StatusGone,
		"nominations share directly — use: shmem share "+req.ID+" [--to <project>]")
}

func (s *Server) handleStagingDiscard(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST required", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ID == "" {
		http.Error(w, "id required", http.StatusBadRequest)
		return
	}
	if err := shareCall(r, "discard_nomination", map[string]any{"nomination_id": req.ID}, nil); err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, map[string]any{"discarded": req.ID})
}

// handleStagingForget clears one nomination without recording a
// decision (forget_nomination), so a later scan may nominate it again.
func (s *Server) handleStagingForget(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST required", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ID == "" {
		http.Error(w, "id required", http.StatusBadRequest)
		return
	}
	if err := shareCall(r, "forget_nomination", map[string]any{"nomination_ids": []string{req.ID}}, nil); err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, map[string]any{"forgotten": req.ID})
}

// standing keeps the share events no later unshare in the same space
// names. The log is newest first, so an unshare is seen before the share
// it retracts.
func standing(log []sharing.LogEntry) []sharing.LogEntry {
	retracted := map[string]bool{}
	var out []sharing.LogEntry
	for _, e := range log {
		key := e.Target + "\x00" + e.FactID
		if e.Event == "unshare" {
			retracted[key] = true
			continue
		}
		if e.Event == "share" && !retracted[key] {
			out = append(out, e)
		}
	}
	return out
}

// handleMemories lists the shares still standing (the /api/memories
// route name is kept for the frontend; the unit is facts now).
func (s *Server) handleMemories(w http.ResponseWriter, r *http.Request) {
	log, err := shareLog(r, "", false)
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	type sharedView struct {
		ID      string `json:"id"`
		Created string `json:"created"`
		Status  string `json:"status"`
		Targets string `json:"targets"`
		Body    string `json:"body"`
		Title   string `json:"title"`
		// FactIDs is what the share placed; Person, whose share it is.
		FactIDs []string `json:"fact_ids"`
		Person  string   `json:"person,omitempty"`
		// SharedBy names the teammate who shared it ("" for your own).
		SharedBy string `json:"shared_by,omitempty"`
	}
	// Bodies join to the local copy of the fact (the log carries ids, not
	// content); one this machine doesn't hold renders an empty body.
	body := func(string) string { return "" }
	if memDB, closeMemDB, err := s.openMemDB(); err == nil {
		defer closeMemDB()
		body = func(id string) string {
			if f, err := memDB.Get(types.FactID(id)); err == nil && f != nil {
				return f.Content
			}
			return ""
		}
	}
	views := []sharedView{}
	for _, e := range standing(log) {
		v := sharedView{
			ID: e.FactID, Created: e.When.Local().Format("2006-01-02 15:04"),
			Status: "shared", Targets: e.Target, Title: e.Heading(),
			Body:    body(e.FactID),
			FactIDs: e.FactIDs, Person: e.Person,
		}
		if !isOwnPerson(e.Person) {
			v.SharedBy = personName(e.Person)
		}
		views = append(views, v)
	}
	writeJSON(w, map[string]any{"memories": views})
}

// handleShares is the audit log: every share, unshare and private
// judgment (discard), newest first, in the ledger's shape.
func (s *Server) handleShares(w http.ResponseWriter, r *http.Request) {
	log, err := shareLog(r, "", true)
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	type entry struct {
		Timestamp time.Time `json:"timestamp"`
		ActorUser string    `json:"actor_user"`
		Action    string    `json:"action"`
		Unit      string    `json:"unit"`
		Selector  string    `json:"selector"`
		Target    string    `json:"target,omitempty"`
		// PlacedIDs is what the share placed: the span, or the one
		// distilled or redacted fact. What that was made from is the
		// Sources list's (/api/shares/sources), not this.
		PlacedIDs []string          `json:"placed_ids,omitempty"`
		Refs      map[string]string `json:"refs,omitempty"`
	}
	if r.URL.Query().Get("active") == "1" {
		log = standing(log)
	}
	entries := []entry{}
	for _, e := range log {
		action := e.Event
		if action == "unshare" {
			action = "revoke"
		}
		entries = append(entries, entry{
			Timestamp: e.When, ActorUser: e.Actor, Action: action, Unit: "fact",
			Selector: e.FactID, Target: e.Target, PlacedIDs: e.FactIDs,
			Refs: map[string]string{"title": e.Heading()},
		})
	}
	sort.SliceStable(entries, func(i, j int) bool { return entries[i].Timestamp.After(entries[j].Timestamp) })
	writeJSON(w, map[string]any{"entries": entries})
}
