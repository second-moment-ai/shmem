package dashboard

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/second-moment-ai/shmem/internal/permissions"
	"github.com/second-moment-ai/shmem/internal/remotedb"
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
	s.mux.HandleFunc("/api/staging/unshare", s.gatedShare(s.handleStagingUnshare))
	s.mux.HandleFunc("/api/staging/targets", s.gatedShare(s.handleStagingTargets))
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

// callShareTool is shareclient.Call; tests answer for the server.
var callShareTool = shareclient.Call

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

// shareCallResult calls a sharing tool whose answer is a sentence for
// people with the result as structured content beside it (share_facts,
// unshare_facts), decoding that content into dst.
func shareCallResult(r *http.Request, tool string, args map[string]any, dst any) error {
	ctx, cancel := context.WithTimeout(r.Context(), shareCallBudget)
	defer cancel()
	if _, err := callShareTool(ctx, tool, args, dst); err != nil {
		msg := err.Error()
		if i := strings.Index(msg, " returned error: "); i >= 0 {
			msg = msg[i+len(" returned error: "):]
		}
		return errors.New(msg)
	}
	return nil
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
	ID          string `json:"id"`
	Status      string `json:"status"`
	Distilled   bool   `json:"distilled"`
	NarratedWhy string `json:"narrated_why,omitempty"`
	SourceCount int    `json:"source_count"`
	Facts       []struct {
		ID      string `json:"id"`
		Content string `json:"content"`
	} `json:"facts"`
	// Dropped are the facts a drop rule would block from shipping.
	Dropped []string `json:"dropped"`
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
	args := map[string]any{"fact_id": id, "limit": 1}
	// A target picked on the card: preview it there, under that space's
	// share filters. An unknown one is refused here, before any share.
	if to := strings.TrimSpace(r.URL.Query().Get("to")); to != "" {
		if err := checkOwnTarget(r, to); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		args["to"] = to
	}
	if err := shareCall(r, "share_show", args, &shown); err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	if shown.Kind != "nomination" {
		writeError(w, http.StatusBadGateway, "your shmem server did not return a nomination preview for "+id)
		return
	}
	p := shown.nominationPreview
	if p.Facts == nil {
		p.Facts = []struct {
			ID      string `json:"id"`
			Content string `json:"content"`
		}{}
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
		Title  string `json:"title"` // joined from the live fact; "(retracted)" when gone
	}
	events := []spaceEvent{}
	for _, e := range log {
		events = append(events, spaceEvent{
			When: e.When.Local().Format("2006-01-02 15:04"), Actor: e.Actor,
			Event: e.Event, FactID: e.FactID, Count: e.Count, Title: e.Snippet,
		})
	}
	// memories counts standing shares (a span once), facts what they
	// placed: the log's Placed column.
	writeJSON(w, map[string]any{"space": space, "memories": held, "facts": placed, "events": events})
}

// checkOwnTarget refuses one of the user's own projects that doesn't
// exist, as `shmem share --to` does without --create: an explicit aim
// at a missing project is likelier a typo than a wish to create one.
// The user's own account written as owner ("alice/notes") is their own
// project, as the server reads it. A project exists when it holds facts
// on the account (list_project_counts, which also counts facts in no
// project as "default") or project_info knows it (a project created
// but still empty). A foreign ref is left to the server, which checks
// it against the spaces it lists for the user.
func checkOwnTarget(r *http.Request, to string) error {
	name := sharing.Publisher{}.OwnTarget(to)
	if _, _, foreign := permissions.ParseProjectRef(name); foreign {
		return nil
	}
	ctx, cancel := context.WithTimeout(r.Context(), shareCallBudget)
	defer cancel()
	var counts struct {
		Counts map[string]int `json:"counts"`
	}
	if _, err := callShareTool(ctx, "list_project_counts", nil, &counts); err == nil && counts.Counts[name] > 0 {
		return nil
	}
	if _, err := callShareTool(ctx, "project_info", map[string]any{"name": name}, nil); err != nil {
		if strings.Contains(err.Error(), "not found") {
			return fmt.Errorf("you have no project named %q — create it first (shmem admin project create %s)", name, name)
		}
		return err
	}
	return nil
}

// handleStagingAccept shares one nomination: share_facts, the call
// `shmem share <n-id> [--to <target>]` makes, so every surface shares
// the same way. No to means the nomination's own target.
func (s *Server) handleStagingAccept(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST required", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		ID string `json:"id"`
		To string `json:"to"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || !strings.HasPrefix(req.ID, "n-") {
		http.Error(w, "nomination id required", http.StatusBadRequest)
		return
	}
	args := map[string]any{"nomination_id": req.ID}
	if to := strings.TrimSpace(req.To); to != "" {
		if err := checkOwnTarget(r, to); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		args["to"] = to
	}
	var res struct {
		FactIDs []string `json:"fact_ids"`
		Snippet string   `json:"snippet"`
		Target  string   `json:"target"`
		// GrantWarning says the share landed but its readers may not
		// see it yet; the card shows it with the result.
		GrantWarning string `json:"grant_warning,omitempty"`
	}
	if err := shareCallResult(r, "share_facts", args, &res); err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	if res.FactIDs == nil {
		res.FactIDs = []string{}
	}
	writeJSON(w, map[string]any{
		"shared": req.ID, "fact_ids": res.FactIDs, "snippet": res.Snippet,
		"target": res.Target, "grant_warning": res.GrantWarning,
	})
}

// handleStagingUnshare undoes a share made from the card: it unshares
// what the nomination placed from the space the card shared it to, and
// only that one (the same facts may be in another space through another
// share), and returns the nomination to review (unshare_facts with
// restage), so the card can be shared again, elsewhere, or discarded.
func (s *Server) handleStagingUnshare(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST required", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		ID   string `json:"id"`
		From string `json:"from"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || !strings.HasPrefix(req.ID, "n-") || req.From == "" {
		http.Error(w, "nomination id and the space it was shared to required", http.StatusBadRequest)
		return
	}
	var res struct {
		Unshared int      `json:"unshared"`
		From     []string `json:"from"`
		Failed   []string `json:"failed"`
		Restaged bool     `json:"restaged"`
	}
	if err := shareCallResult(r, "unshare_facts", map[string]any{"fact_id": req.ID, "from": req.From, "restage": true}, &res); err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, map[string]any{
		"unshared": req.ID, "count": res.Unshared, "from": res.From,
		"failed": res.Failed, "restaged": res.Restaged,
	})
}

// handleStagingTargets lists where a nomination can be shared, for the
// card's target picker: the projects the server has for the user, and
// the spaces it lists as shared with them. Both come from the server,
// which is what checks a target when it is used; the local store's
// project tags would offer names the server refuses. The picker also
// takes free text, and the server stays the authority.
func (s *Server) handleStagingTargets(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), shareCallBudget)
	defer cancel()
	// Your projects are the ones holding facts on your account, plus
	// the ones created and still empty: what checkOwnTarget accepts. A
	// shared space's own tag is listed below, as a space.
	own, ownErr := []string{}, ""
	var counts struct {
		Counts map[string]int `json:"counts"`
	}
	if _, err := callShareTool(ctx, "list_project_counts", nil, &counts); err != nil {
		ownErr = err.Error()
	} else {
		for name, n := range counts.Counts {
			if _, _, foreign := permissions.ParseProjectRef(name); n > 0 && !foreign {
				own = append(own, name)
			}
		}
	}
	// Projects created but still empty hold no facts; list_projects
	// names them (their config dirs).
	if text, err := callShareTool(ctx, "list_projects", nil, nil); err == nil {
		for _, name := range parseProjectList(text) {
			if !slices.Contains(own, name) {
				own = append(own, name)
			}
		}
	}
	shared, sharedErr := []string{}, ""
	if text, err := callShareTool(ctx, "list_shared_projects", nil, nil); err != nil {
		sharedErr = err.Error()
	} else if refs, err := remotedb.ParseSharedProjects(text); err != nil {
		sharedErr = err.Error()
	} else if refs != nil {
		shared = refs
	}
	sort.Strings(own)
	sort.Strings(shared)
	writeJSON(w, map[string]any{"own": own, "shared": shared, "own_error": ownErr, "shared_error": sharedErr})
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
			Status: "shared", Targets: e.Target, Title: e.Snippet,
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
			Refs: map[string]string{"title": e.Snippet},
		})
	}
	sort.SliceStable(entries, func(i, j int) bool { return entries[i].Timestamp.After(entries[j].Timestamp) })
	writeJSON(w, map[string]any{"entries": entries})
}

// projectListLine is one project in list_projects' answer:
// "  <name> (<n> facts)…".
var projectListLine = regexp.MustCompile(`^  (\S+) \(\d+ facts\)`)

// parseProjectList reads the project names out of list_projects' answer.
func parseProjectList(text string) []string {
	var out []string
	for _, line := range strings.Split(text, "\n") {
		if m := projectListLine.FindStringSubmatch(line); m != nil {
			out = append(out, m[1])
		}
	}
	return out
}
