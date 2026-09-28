package dashboard

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"sort"
	"strings"

	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/shares"
	"github.com/second-moment-ai/shmem/internal/staging"
	"github.com/second-moment-ai/shmem/internal/types"
)

// Sharing surface: nominations awaiting a decision, actively-shared
// facts, the space log, and the audit ledger. Reads are plain views
// over the same stores the CLI uses; discard calls the same
// internal/staging helper the CLI calls, so a decision made in either
// surface is identical (ledger entry, never-re-nominate dedup).

func (s *Server) registerSharingRoutes() {
	s.mux.HandleFunc("/api/staging", s.gatedShare(s.handleStaging))
	s.mux.HandleFunc("/api/staging/accept", s.gatedShare(s.handleStagingAccept))
	s.mux.HandleFunc("/api/staging/discard", s.gatedShare(s.handleStagingDiscard))
	s.mux.HandleFunc("/api/memories", s.gatedShare(s.handleMemories))
	s.mux.HandleFunc("/api/shares", s.gatedShare(s.handleShares))
	s.mux.HandleFunc("/api/spacelog", s.gatedShare(s.handleSpaceLog))
}

// gatedShare refuses a sharing route when the hard kill switch is set,
// so the dashboard's Sharing page disables under SHMEM_SHARING=off
// exactly like the MCP tools' localOnly and the CLI verbs — otherwise
// the documented "disables ALL sharing surfaces" guarantee has a hole.
func (s *Server) gatedShare(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if staging.SharingDisabled() {
			writeError(w, http.StatusForbidden, staging.ErrSharingDisabled.Error())
			return
		}
		h(w, r)
	}
}

func (s *Server) handleStaging(w http.ResponseWriter, r *http.Request) {
	status := r.URL.Query().Get("status")
	if status == "" {
		status = staging.StatusStaged
	}
	ib, err := staging.Open(projects.GetShmemRoot())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer ib.Close()
	items, err := ib.List(status)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	pending, _ := ib.StagedCount()
	autoShared, _ := ib.List(staging.StatusAutoShared)
	cfg, _ := staging.LoadRulesConfig(projects.GetShmemRoot())
	autoProjects := map[string]string{}
	for _, p := range cfg.Projects {
		if p.Mode == staging.ModeShare {
			target := p.Target
			if target == "" {
				target = cfg.DefaultTarget()
			}
			autoProjects[p.Project] = p.Mode + " → " + target
		}
	}
	writeJSON(w, map[string]any{
		"items": items, "pending_count": pending,
		"auto_shared": autoShared, "rules": cfg.Rules, "auto_projects": autoProjects,
	})
}

// handleSpaceLog renders the audience-visible log of a space: the
// share-events replicated with it (works on pulled spaces too).
func (s *Server) handleSpaceLog(w http.ResponseWriter, r *http.Request) {
	space := r.URL.Query().Get("space")
	if space == "" {
		// The frontend passes no space; default to the user's configured
		// default-target, not a hardcoded name — otherwise the Space Log
		// is always empty for anyone whose default-target isn't
		// "team-memories".
		space = "team-memories"
		if cfg, err := staging.LoadRulesConfig(projects.GetShmemRoot()); err == nil {
			space = cfg.DefaultTarget()
		}
	}
	memDB, closeMemDB, err := s.openMemDB()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer closeMemDB()
	facts, err := memDB.Store.AllByProject(space)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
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
	// Events carry ids only; titles join to the live fact at render
	// time so a retracted fact leaves no residue in the log.
	live := map[string]string{}
	for _, f := range facts {
		if f.Metadata["kind"] != "share-event" {
			line := f.Content
			if i := strings.IndexByte(line, '\n'); i >= 0 {
				line = line[:i]
			}
			live[string(f.ID)] = strings.TrimSpace(strings.TrimLeft(line, "# "))
		}
	}
	var events []spaceEvent
	held := 0
	for _, f := range facts {
		if f.Metadata["kind"] != "share-event" {
			held++
			continue
		}
		// A share event names a whole span in fact_ids. Resolve status
		// per member, not off the first id alone: a partially-retracted
		// span (only some members unshared) must not read as fully
		// "(retracted)" while its other members are still live.
		var ids []string
		for _, raw := range strings.Split(f.Metadata["fact_ids"], ",") {
			if id := strings.TrimSpace(raw); id != "" {
				ids = append(ids, id)
			}
		}
		firstID, liveTitle, liveCount := "", "", 0
		for _, id := range ids {
			if firstID == "" {
				firstID = id
			}
			if t := live[id]; t != "" {
				liveCount++
				if liveTitle == "" {
					liveTitle = t
				}
			}
		}
		title := liveTitle
		switch {
		case liveCount == 0:
			title = "(retracted)"
		case liveCount < len(ids):
			title = fmt.Sprintf("%s (%d of %d still shared)", liveTitle, liveCount, len(ids))
		}
		events = append(events, spaceEvent{
			When: f.Timestamp.Format("2006-01-02 15:04"), Actor: f.Metadata["actor"],
			Event: f.Metadata["event"], FactID: firstID,
			Count: f.Metadata["count"], Title: title,
		})
	}
	sort.Slice(events, func(i, j int) bool { return events[i].When > events[j].When })
	writeJSON(w, map[string]any{"space": space, "memories": held, "events": events})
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
	if err := staging.Discard(projects.GetShmemRoot(), req.ID, os.Getenv("SHMEM_CALLER_USER"), "dashboard"); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, map[string]any{"discarded": req.ID})
}

// handleMemories lists actively-shared facts (the /api/memories route
// name is kept for the frontend; the unit is facts now).
func (s *Server) handleMemories(w http.ResponseWriter, r *http.Request) {
	ledger, err := shares.Open(projects.GetShmemRoot())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	active, err := ledger.ActiveShares()
	ledger.Close()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	type sharedView struct {
		ID          string `json:"id"`
		Created     string `json:"created"`
		Status      string `json:"status"`
		Targets     string `json:"targets"`
		Body        string `json:"body"`
		Title       string `json:"title"`
		SourceCount int    `json:"source_count"`
	}
	// Bodies join to the LIVE fact (events and ledger rows carry ids,
	// not content); a fact since deleted renders an empty body.
	memDB, closeMemDB, derr := s.openMemDB()
	liveBody := func(id string) string { return "" }
	if derr == nil {
		defer closeMemDB()
		liveBody = func(id string) string {
			if f, err := memDB.Get(types.FactID(id)); err == nil && f != nil {
				return f.Content
			}
			return ""
		}
	}
	views := make([]sharedView, 0, len(active))
	for _, e := range active {
		if e.Unit != shares.UnitFact {
			continue
		}
		views = append(views, sharedView{
			ID: e.Selector, Created: e.Timestamp.Format("2006-01-02 15:04"),
			Status: "shared", Targets: e.Target, Title: e.Refs["snippet"],
			Body: liveBody(e.Selector), SourceCount: len(e.SourceIDs),
		})
	}
	writeJSON(w, map[string]any{"memories": views})
}

func (s *Server) handleShares(w http.ResponseWriter, r *http.Request) {
	ledger, err := shares.Open(projects.GetShmemRoot())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer ledger.Close()

	var entries []shares.Entry
	if r.URL.Query().Get("active") == "1" {
		entries, err = ledger.ActiveShares()
	} else {
		entries, err = ledger.List(shares.Filter{Limit: 200})
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, map[string]any{"entries": entries})
}
