package dashboard

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/second-moment-ai/shmem/internal/ignoresync"
	"github.com/second-moment-ai/shmem/internal/permissions"
	"github.com/second-moment-ai/shmem/internal/projects"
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
	s.mux.HandleFunc("/api/staging/retarget", s.gatedShare(s.handleStagingRetarget))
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
var callShareTool = func(ctx context.Context, tool string, args map[string]any, dst any) (string, error) {
	switch tool {
	case "share_facts":
		// The server filters a share with its copy of the .shmemignore
		// rules: a rule edited on this machine must reach it first, and
		// one that can't stops the share.
		if _, err := ignoresync.BeforeShare(ctx); err != nil {
			return "", err
		}
	case "share_show":
		// The preview is filtered the same way, but shares nothing.
		_, _ = ignoresync.BeforeShare(ctx)
	}
	return shareSession.Call(ctx, tool, args, dst)
}

// serverError restates a sharing call's error for the page: the
// server's own message, without the transport's prefix.
func serverError(err error) error {
	if errors.As(err, new(*ignoresync.ShareBlockedError)) {
		return err
	}
	msg := err.Error()
	if i := strings.Index(msg, " returned error: "); i >= 0 {
		msg = msg[i+len(" returned error: "):]
	}
	return errors.New(msg)
}

// CloseSharing closes the dashboard's session to the server, for a
// dashboard shutting down: the server keeps an idle session until it
// is told to drop it.
func CloseSharing() { _ = shareSession.Close() }

// shareCallBudget bounds one server call behind a sharing view.
const shareCallBudget = 15 * time.Second

// projectInfoFanout caps the project_info calls the share-target picker
// has in flight at once.
const projectInfoFanout = 8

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
		return serverError(err)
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
		return serverError(err)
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
	args := map[string]any{"fact_id": id, "limit": 1}
	// A target picked on the card: preview it there, under that space's
	// share filters. An unknown one is refused here, before any share.
	if to := strings.TrimSpace(r.URL.Query().Get("to")); to != "" {
		if err := checkTarget(r, to); err != nil {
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

// checkTarget refuses a target picked on a card that sharing to would
// not reach anyone, before anything ships. The picker offers only
// targets that do (see handleStagingTargets); free text is checked the
// same way:
//   - one of the user's own projects (bare, or with their own account
//     as owner, as the server reads it) must exist and be shared with a
//     group: a share into a project nobody can read only files the facts
//     there;
//   - a space shared with the user must grant them write; a space the
//     server doesn't list is left to share_show, which refuses it with
//     the near-match hint.
func checkTarget(r *http.Request, to string) error {
	name := sharing.Publisher{}.OwnTarget(to)
	if err := projects.ShareTargetError(name); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(r.Context(), shareCallBudget)
	defer cancel()
	if _, _, foreign := permissions.ParseProjectRef(name); foreign {
		spaces, err := sharedSpaces(ctx)
		if err != nil {
			return nil // can't tell: the server decides on share
		}
		if perms, listed := spaces[name]; listed && !strings.Contains(perms, "w") {
			return fmt.Errorf("you can only read %s, not share into it", name)
		}
		return nil
	}
	shared, err := ownProjectShared(ctx, name)
	if err != nil {
		if strings.Contains(err.Error(), "not found") {
			return fmt.Errorf("you have no project named %q — create it first (shmem admin project create %s)", name, name)
		}
		return err
	}
	if !shared {
		return fmt.Errorf("%s isn't shared with anyone, so sharing to it would only file the facts there — share the project with a group first (shmem admin project share %s -g <group>)", name, name)
	}
	return nil
}

// ownProjectShared reports whether one of the user's own projects is
// shared with a group: project_info lists its grants.
func ownProjectShared(ctx context.Context, name string) (bool, error) {
	text, err := callShareTool(ctx, "project_info", map[string]any{"name": name}, nil)
	if err != nil {
		return false, err
	}
	return strings.Contains(text, "\n  shared: group="), nil
}

// sharedSpaceLine is one grant in list_shared_projects' answer:
// "  owner/name (group=…, perms=…)".
var sharedSpaceLine = regexp.MustCompile(`(?m)^\s*(\S+/\S+) \(group=[^,]*, perms=([a-z]*)\)`)

// sharedSpaces maps each space shared with the user to its permissions,
// merged across the groups that grant it.
func sharedSpaces(ctx context.Context) (map[string]string, error) {
	text, err := callShareTool(ctx, "list_shared_projects", nil, nil)
	if err != nil {
		return nil, err
	}
	if _, err := remotedb.ParseSharedProjects(text); err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, m := range sharedSpaceLine.FindAllStringSubmatch(text, -1) {
		out[m[1]] += m[2]
	}
	return out, nil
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
		// Expect is where the card says it shares. With no to, the
		// server sends it where it is aimed now, which another surface
		// may have changed since the page loaded: refused when they
		// differ, so nothing ships somewhere the user wasn't shown.
		Expect string `json:"expect"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || !strings.HasPrefix(req.ID, "n-") {
		http.Error(w, "nomination id required", http.StatusBadRequest)
		return
	}
	if expect := strings.TrimSpace(req.Expect); expect != "" && strings.TrimSpace(req.To) == "" {
		var st shareStatus
		if err := shareCall(r, "share_status", nil, &st); err != nil {
			writeError(w, http.StatusBadGateway, err.Error())
			return
		}
		for _, it := range st.Nominations {
			if it.ID != req.ID {
				continue
			}
			if aim := cmp.Or(it.Aim(), st.DefaultTarget); aim != expect {
				writeError(w, http.StatusConflict, fmt.Sprintf("it now shares to %s, not %s: it was moved since this page loaded. Refresh to see it", aim, expect))
				return
			}
			break
		}
	}
	args := map[string]any{"nomination_id": req.ID}
	if to := strings.TrimSpace(req.To); to != "" {
		if err := checkTarget(r, to); err != nil {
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

// handleStagingRetarget aims a nomination at another target
// (retarget_nomination), so sharing it from the card, the CLI or an
// agent sends it there. An empty to, or the nomination's own target,
// clears the choice. A bare name must be one of the user's projects, as
// for a share.
func (s *Server) handleStagingRetarget(w http.ResponseWriter, r *http.Request) {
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
	to := strings.TrimSpace(req.To)
	if to != "" {
		if err := checkTarget(r, to); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	var res staging.RetargetResult
	if err := shareCallResult(r, "retarget_nomination", map[string]any{"nomination_id": req.ID, "to": to}, &res); err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, res)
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
// card's target picker: the user's own projects that are shared with a
// group, and the spaces shared with the user that they can write to.
// Those are the targets checkTarget accepts; a project nobody else can
// read is left out, since sharing to it would only file the facts there.
// list_projects names every project in the store, and each is asked
// about with project_info; only one with its own config dir can carry
// grants, so the rest come back unshared.
func (s *Server) handleStagingTargets(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), shareCallBudget)
	defer cancel()
	// The spaces shared with the user are fetched alongside the own
	// projects' checks, so a long fan-out can't use up the budget
	// before they are asked for.
	type spacesResult struct {
		spaces map[string]string
		err    error
	}
	spacesCh := make(chan spacesResult, 1)
	go func() {
		spaces, err := sharedSpaces(ctx)
		spacesCh <- spacesResult{spaces, err}
	}()
	own, ownErr := []string{}, ""
	if text, err := callShareTool(ctx, "list_projects", nil, nil); err != nil {
		ownErr = err.Error()
	} else {
		// list_projects names every project in the store, so an account
		// with many tags would otherwise send that many project_info
		// calls at once, all inside one budget.
		// The default project is never a share target (it holds the facts
		// in no project), so it is not asked about.
		var names []string
		for _, name := range parseProjectList(text) {
			if !projects.IsDefault(name) {
				names = append(names, name)
			}
		}
		shared := make([]bool, len(names))
		answered := make([]bool, len(names))
		errs := make([]error, len(names))
		sem := make(chan struct{}, projectInfoFanout)
		var wg sync.WaitGroup
		for i, name := range names {
			wg.Add(1)
			go func() {
				defer wg.Done()
				select {
				case sem <- struct{}{}:
				case <-ctx.Done():
					return
				}
				defer func() { <-sem }()
				shared[i], errs[i] = ownProjectShared(ctx, name)
				answered[i] = errs[i] == nil
			}()
		}
		wg.Wait()
		for i, name := range names {
			if shared[i] {
				own = append(own, name)
			}
		}
		// A project that wasn't answered, because a call failed or the
		// budget ran out first, is left out of the list; say so rather
		// than show a short list as whole. A budget that ran out after
		// the last answer is no loss and goes unreported.
		missed := 0
		var cause error
		for i, ok := range answered {
			if !ok {
				missed++
				if cause == nil {
					cause = errs[i]
				}
			}
		}
		if missed > 0 {
			if err := ctx.Err(); err != nil {
				cause = err
			}
			ownErr = fmt.Sprintf("checked only %d of %d projects: %v", len(names)-missed, len(names), cause)
		}
	}
	writable, sharedErr := []string{}, ""
	if got := <-spacesCh; got.err != nil {
		sharedErr = got.err.Error()
	} else {
		for ref, perms := range got.spaces {
			if strings.Contains(perms, "w") {
				writable = append(writable, ref)
			}
		}
	}
	sort.Strings(own)
	sort.Strings(writable)
	writeJSON(w, map[string]any{"own": own, "shared": writable, "own_error": ownErr, "shared_error": sharedErr})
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

// projectListLine is one project in list_projects' answer:
// "  <name> (<n> facts)…", optionally marked current with " *". Older
// multi-user servers answer with the bare "  <name>" (or "  <name> *").
// A tag with a space in it is skipped: it cannot name a config dir, so it
// cannot carry grants and is never a share target.
var projectListLine = regexp.MustCompile(`^  (\S+)(?: \*| \(\d+ facts\).*)?$`)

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
