// Package dashboard provides a local web dashboard for shmem data.
package dashboard

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/qa"
	"github.com/second-moment-ai/shmem/internal/shareclient"
	"github.com/second-moment-ai/shmem/internal/sharing"
	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/sync"
	"github.com/second-moment-ai/shmem/internal/types"
	"github.com/second-moment-ai/shmem/internal/usage"
	"github.com/second-moment-ai/shmem/internal/usagerec"
)

// Server holds the dashboard HTTP server state.
type Server struct {
	mux            *http.ServeMux
	handler        http.Handler // mux behind guard (guard.go)
	token          string       // required to read or change memory (guard.go)
	session        string       // this run's sign-in cookie value (guard.go)
	routingLLM     llm.LLM
	qaLLM          llm.LLM
	defaultProject string
	cache          *insightCache

	// dbCache holds the long-lived *MemoryDB so the dashboard doesn't
	// rebuild keyword + temporal indexes on every API request. The
	// disk-is-ground-truth contract still holds — db.Cache uses
	// SQLite's PRAGMA data_version to invalidate when a sibling
	// process writes (a CLI write, a shmem-mcp write, a hosted-mode
	// pull, etc.). nil when the path can't be opened at startup; the
	// fallback path re-opens uncached.
	dbCache *db.Cache
}

// NewServer creates a new dashboard server.
// defaultProject is used when no ?project= parameter is specified.
func NewServer(routingLLM, qaLLM llm.LLM, defaultProject string) *Server {
	s := &Server{
		mux:            http.NewServeMux(),
		routingLLM:     routingLLM,
		qaLLM:          qaLLM,
		defaultProject: defaultProject,
		cache:          newInsightCache(),
		token:          newToken(),
		session:        newToken(),
	}
	s.handler = s.guard(s.mux)

	// Best-effort: build the DB cache up front. A failure here
	// (missing data root, permissions, etc.) is non-fatal — the
	// per-handler openMemDB falls back to an uncached Open, which is
	// what the dashboard did before this cache existed.
	if c, err := db.NewCache(projects.GetActiveDBPath(), routingLLM); err == nil {
		s.dbCache = c
	} else {
		log.Printf("dashboard: DB cache init failed (%v); falling back to per-request Open", err)
	}

	// API routes
	s.mux.HandleFunc("/api/config", s.handleConfig)
	s.mux.HandleFunc("/api/overview", s.handleOverview)
	s.mux.HandleFunc("/api/activity", s.handleActivity)
	s.mux.HandleFunc("/api/users", s.handleUsers)
	s.mux.HandleFunc("/api/facts", s.handleFacts)
	s.mux.HandleFunc("/api/ask", s.handleAsk)
	s.mux.HandleFunc("/api/projects", s.handleProjects)
	s.mux.HandleFunc("/api/insights", s.handleInsights)
	s.mux.HandleFunc("/api/insights/accomplishments", s.handleAccomplishments)
	s.mux.HandleFunc("/api/insights/open-threads", s.handleOpenThreads)
	s.mux.HandleFunc("/api/insights/decisions", s.handleDecisions)
	s.mux.HandleFunc("/api/facts/", s.handleFactByID) // GET, DELETE /api/facts/:id
	s.registerSharingRoutes()

	// Static files
	staticFS, err := fs.Sub(staticFiles, "static")
	if err != nil {
		log.Fatalf("embed static: %v", err)
	}
	s.mux.Handle("/", http.FileServer(http.FS(staticFS)))

	return s
}

// ServeHTTP implements http.Handler.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.handler.ServeHTTP(w, r)
}

// resolveProject returns the project tag to filter by. Empty string means
// "no project filter" — show data across all projects. Empty + server
// defaultProject is also treated as no-filter so the dashboard's main
// view shows the full unified DB by default.
func (s *Server) resolveProject(explicit string) string {
	if explicit != "" {
		return explicit
	}
	return ""
}

// openMemDB returns a *MemoryDB for this request. When the server's
// dbCache is healthy it returns the cached handle (sub-millisecond, no
// index rebuild); otherwise it falls back to an uncached db.Open.
//
// The caller MUST NOT call Close() on the returned DB when it came
// from the cache; the cache owns lifecycle. To keep call sites
// uniform with the original "defer memDB.Close()" pattern, we return
// a cleanup func that callers can defer — it's a no-op on the cached
// path and a real Close on the fallback path. After a write through
// this DB, callers must additionally call s.markDBDirty() so the
// next read reloads (same-connection writes don't bump
// PRAGMA data_version).
func (s *Server) openMemDB() (*db.MemoryDB, func(), error) {
	if s.dbCache != nil {
		d, release, err := s.dbCache.Get()
		if err == nil {
			return d, release, nil
		}
		// Cache load failed — fall through to uncached.
	}
	d, err := db.Open(projects.GetActiveDBPath(), s.routingLLM, nil)
	if err != nil {
		return nil, func() {}, err
	}
	return d, func() { _ = d.Close() }, nil
}

// markDBDirty flags the cache so the next openMemDB reload from disk.
// No-op if the cache is unhealthy. Call this after a same-connection
// write inside a handler.
func (s *Server) markDBDirty() {
	if s.dbCache != nil {
		s.dbCache.MarkDirty()
	}
}

// DBCache exposes the server's DB cache so callers outside this package
// (the dashboard's hosted-mode pull loop in cli/dashboard.go) can share
// the same long-lived MemoryDB instead of opening their own uncached
// copy of the same file. May be nil if cache init failed at startup.
func (s *Server) DBCache() *db.Cache {
	return s.dbCache
}

// openStore opens the FactStore inside the unified DB for read-only
// aggregate queries (FactsByDay, ActiveWeeks, etc.). Aggregates are
// currently DB-wide (across all projects); per-project aggregates are
// follow-up work — see TODO in handlers that take a project query
// parameter.
func (s *Server) openStore() (*store.FactStore, error) {
	return store.Open(filepath.Join(projects.GetActiveDBPath(), "facts"))
}

func writeJSON(w http.ResponseWriter, data any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(data)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

func (s *Server) handleConfig(w http.ResponseWriter, r *http.Request) {
	cfg := map[string]any{
		"default_project": s.defaultProject,
	}
	// Which account and server this dashboard reads, for the page to
	// show: two dashboards open at once (a test instance beside the
	// real one) otherwise differ only by port.
	if r, ok := shareclient.Remote(); ok {
		if u, err := url.Parse(r.URL); err == nil && u.Host != "" {
			cfg["server"] = u.Host
		}
		if acct := sync.CachedAccount(r.Name); acct != "" {
			cfg["account"] = acct
		}
	}
	writeJSON(w, cfg)
}

func (s *Server) handleOverview(w http.ResponseWriter, r *http.Request) {
	project := s.resolveProject(r.URL.Query().Get("project"))

	st, err := s.openStore()
	if err != nil {
		writeError(w, 500, err.Error())
		return
	}
	defer st.Close()

	// Facts are memories: source counts leave out share events, so the
	// total is their sum, scoped or not.
	sourceCounts, _ := st.Stats(project)
	factCount := 0
	for _, n := range sourceCounts {
		factCount += n
	}
	callers, _ := st.DistinctCallers(project)
	recent, _ := st.RecentFacts(10, project)
	activity, _ := st.FactsByDay(90, project)
	// WAW and ActiveWeeks query the activity_log table, which has no
	// project column today — they stay unscoped. The frontend hides
	// these cards when a project is selected so the user isn't told
	// "your project is active 4/4 weeks" when the underlying count is
	// actually across the whole store. TODO: add project to
	// activity_log via migration if/when this becomes load-bearing.
	activeWeeks, _ := st.ActiveWeeks(4)
	waw, _ := st.WAW(4)

	// The same projects the dropdown lists: the store's, not just the
	// legacy registry, which is empty on most installs.
	projectList, _ := listProjects(st)

	writeJSON(w, map[string]any{
		"fact_count":    factCount,
		"user_count":    len(callers),
		"project_count": len(projectList),
		"sources":       sourceCounts,
		"recent":        factsToJSON(recent),
		"activity":      activity,
		"active_weeks":  activeWeeks,
		"waw":           waw,
		"project_scope": project, // "" when global; tag when scoped
	})
}

func (s *Server) handleActivity(w http.ResponseWriter, r *http.Request) {
	project := s.resolveProject(r.URL.Query().Get("project"))
	daysStr := r.URL.Query().Get("days")
	days := 90
	if daysStr != "" {
		fmt.Sscanf(daysStr, "%d", &days)
	}

	st, err := s.openStore()
	if err != nil {
		writeError(w, 500, err.Error())
		return
	}
	defer st.Close()

	activity, _ := st.FactsByDay(days, project)
	recent, _ := st.RecentFacts(20, project)

	writeJSON(w, map[string]any{
		"activity":      activity,
		"recent":        factsToJSON(recent),
		"days":          days,
		"project_scope": project,
	})
}

func (s *Server) handleUsers(w http.ResponseWriter, r *http.Request) {
	project := s.resolveProject(r.URL.Query().Get("project"))

	st, err := s.openStore()
	if err != nil {
		writeError(w, 500, err.Error())
		return
	}
	defer st.Close()

	users, err := st.UserStats(project)
	if err != nil {
		writeError(w, 500, err.Error())
		return
	}

	writeJSON(w, map[string]any{
		"users":         users,
		"project_scope": project,
	})
}

func (s *Server) handleFacts(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodDelete {
		s.handleFactsBulkDelete(w, r)
		return
	}

	project := r.URL.Query().Get("project")
	query := r.URL.Query().Get("q")
	limitStr := r.URL.Query().Get("limit")
	limit := 20
	if limitStr != "" {
		fmt.Sscanf(limitStr, "%d", &limit)
	}

	memDB, closeMemDB, err := s.openMemDB()
	if err != nil {
		writeError(w, 500, err.Error())
		return
	}
	defer closeMemDB()

	if query == "" {
		// No query — return recent facts (optionally project-filtered).
		// This is passive browsing of the most-recent feed, not a reach
		// for memory in response to a question, so we don't log
		// activity. Only the keyword-search branch below counts.
		var recent []types.Fact
		if project != "" {
			recent, _ = memDB.Store.AllByFilter(store.FactFilter{Project: project})
			if len(recent) > limit {
				recent = recent[len(recent)-limit:] // tail = most recent in chrono order
			}
		} else {
			recent, _ = memDB.Store.RecentFacts(limit, project)
		}
		writeJSON(w, map[string]any{
			"facts": factsToJSON(recent),
			"total": len(recent),
		})
		return
	}

	// User searched for something — that's a real reach for memory.
	// Mirror the CLI's defer-log-with-outcome pattern (PR #104): start
	// as "attempted", upgrade along the success path. Caller_agent is
	// "dashboard" so downstream analysis can distinguish dashboard
	// reaches from CLI / MCP / agent-issued ones.
	status := "attempted"
	rec := newDashboardRead(usage.KindRecall)
	defer func() {
		_ = memDB.Store.LogRead("recall", status, "", "dashboard", finishDashboardRead(rec))
	}()

	// Keyword search via Recall, then project-tag post-filter.
	recallLimit := limit
	if project != "" {
		recallLimit = limit * 10 // over-fetch to compensate for filter
	}
	start := time.Now()
	result, err := memDB.Recall(query, recallLimit, 0)
	elapsed := time.Since(start)
	if rec != nil {
		rec.RetrievalMs = usage.Ms(elapsed.Milliseconds())
	}
	if err != nil {
		status = "failed"
		writeError(w, 500, err.Error())
		return
	}
	facts := result.Facts
	if project != "" {
		filtered := facts[:0]
		for _, f := range facts {
			if f.Project == project {
				filtered = append(filtered, f)
			}
		}
		facts = filtered
		if len(facts) > limit {
			facts = facts[:limit]
		}
	}
	if len(facts) == 0 {
		status = "no_facts"
	} else {
		status = "succeeded"
	}
	if rec != nil {
		rec.Project = project
		usagerec.Recall(rec, facts)
		ids := make([]string, 0, len(facts))
		for _, f := range facts {
			ids = append(ids, string(f.ID))
		}
		logDashboardRetrievals(memDB.Store, "recall", ids, query, rec)
	}

	writeJSON(w, map[string]any{
		"read_id":    readID(rec),
		"facts":      factsToJSON(facts),
		"total":      len(facts),
		"query":      query,
		"elapsed_ms": elapsed.Milliseconds(),
	})
}

func (s *Server) handleAsk(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, 405, "method not allowed")
		return
	}

	var req struct {
		Question string `json:"question"`
		Project  string `json:"project"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, 400, "invalid JSON body")
		return
	}
	if strings.TrimSpace(req.Question) == "" {
		writeError(w, 400, "question is required")
		return
	}

	memDB, closeMemDB, err := s.openMemDB()
	if err != nil {
		writeError(w, 500, err.Error())
		return
	}
	defer closeMemDB()

	// Defer-log every dashboard ask, regardless of outcome. Same shape
	// as cli/ask.go (PR #104): status upgrades along the success path
	// so downstream analysis can separate "user asked but LLM was
	// unavailable" from "user asked and got an answer." caller_agent
	// is "dashboard" so this traffic is distinguishable from CLI / MCP
	// reaches.
	status := "attempted"
	rec := newDashboardRead(usage.KindAsk)
	defer func() {
		_ = memDB.Store.LogRead("ask", status, "", "dashboard", finishDashboardRead(rec))
	}()

	pipeline, err := qa.NewPipeline(memDB, s.qaLLM)
	if err != nil {
		status = "llm_unavailable"
		writeError(w, 503, fmt.Sprintf("QA unavailable: %v", err))
		return
	}

	// Apply the project filter the user picked from the selector. The
	// dashboard's cwd isn't meaningful (it's the shmem-mcp/dashboard
	// process cwd, not a user "project dir"), so there's no auto-
	// default and no auto-broaden — explicit project from req or
	// nothing.
	project := s.resolveProject(req.Project)
	var filter qa.FactFilter
	if project != "" {
		filter = func(f types.Fact) bool { return f.Project == project }
	}

	start := time.Now()
	result, err := pipeline.Ask(req.Question, 50, filter, qa.AskOptions{Asker: dashboardAsker()})
	elapsed := time.Since(start)
	if err != nil {
		status = "llm_unavailable"
		writeError(w, 500, err.Error())
		return
	}
	if result.FactsConsulted == 0 {
		status = "no_facts"
	} else {
		status = "succeeded"
	}
	if rec != nil {
		rec.Project = project
		rec.Model = usage.ModelOf(s.qaLLM)
		usagerec.Ask(rec, memDB.Store, result)
		logDashboardRetrievals(memDB.Store, "ask", result.FactIDs, req.Question, rec)
	}
	citations := result.Citations
	if citations == nil {
		citations = []qa.Citation{}
	}
	base := "http://" + r.Host
	for i := range citations {
		citations[i].URL = FactURL(base, citations[i].FactID)
	}

	writeJSON(w, map[string]any{
		"answer":           result.RawResponse,
		"answer_marked":    result.MarkedResponse,
		"answer_extracted": result.Answer,
		"question_type":    string(result.QuestionType),
		"facts_consulted":  result.FactsConsulted,
		"facts_dropped":    result.FactsDropped,
		"facts_excerpted":  result.FactsExcerpted,
		"retrieval_ms":     result.RetrievalMs,
		"synthesis_ms":     result.SynthesisMs,
		"total_ms":         elapsed.Milliseconds(),
		"project_scope":    project,
		"citations":        citations,
		"read_id":          readID(rec),
	})
}

func (s *Server) handleProjects(w http.ResponseWriter, r *http.Request) {
	st, err := s.openStore()
	if err != nil {
		writeError(w, 500, err.Error())
		return
	}
	defer st.Close()

	result, err := listProjects(st)
	if err != nil {
		writeError(w, 500, err.Error())
		return
	}
	writeJSON(w, map[string]any{"projects": result})
}

type projectJSON struct {
	Name        string `json:"name"`
	FactCount   int    `json:"fact_count"`
	Description string `json:"description"`
	CreatedAt   string `json:"created_at"`
	IsCurrent   bool   `json:"is_current"`
}

// listProjects lists the store's projects with their fact counts.
//
// Project tags + fact counts come from the unified DB (memberships, see
// FactCountsByProject), not from the legacy projects.json listing. The
// registry is unioned in so registered-but-empty tags still appear.
//
// Facts in no project come back from the store under "". They are the
// default project — selecting or pruning "default" acts on exactly them
// (see projectCondition) — so they are listed under that name rather than
// as a nameless project (projects.FoldCounts).
func listProjects(st *store.FactStore) ([]projectJSON, error) {
	counts, err := st.FactCountsByProject()
	if err != nil {
		return nil, err
	}

	current := projects.GetCurrentProject()
	descByName := make(map[string]string)
	createdByName := make(map[string]time.Time)
	registry, _ := projects.ListProjects()
	for _, p := range registry {
		descByName[p.Name] = p.Description
		createdByName[p.Name] = p.CreatedAt
	}

	seen := make(map[string]bool)
	result := []projectJSON{}
	for tag, n := range projects.FoldCounts(counts) {
		seen[tag] = true
		result = append(result, projectJSON{
			Name:        tag,
			FactCount:   n,
			Description: descByName[tag],
			CreatedAt:   createdByName[tag].Format(time.RFC3339),
			IsCurrent:   tag == current,
		})
	}
	for _, p := range registry {
		// An empty default bucket isn't listed, whatever dirs exist.
		if seen[p.Name] || projects.IsDefault(p.Name) {
			continue
		}
		result = append(result, projectJSON{
			Name:        p.Name,
			FactCount:   0,
			Description: p.Description,
			CreatedAt:   p.CreatedAt.Format(time.RFC3339),
			IsCurrent:   p.Name == current,
		})
	}
	return result, nil
}

func (s *Server) handleFactByID(w http.ResponseWriter, r *http.Request) {
	// Extract fact ID from path: /api/facts/{id}
	id := strings.TrimPrefix(r.URL.Path, "/api/facts/")
	if id == "" {
		writeError(w, 400, "fact ID required")
		return
	}

	// project param is ignored — a fact ID is unambiguous in the
	// unified DB regardless of project tag.
	_ = r.URL.Query().Get("project")

	if r.Method == http.MethodGet {
		if fact, ok := strings.CutSuffix(id, "/session"); ok {
			s.handleFactSession(w, r, fact)
			return
		}
		s.handleFactGet(w, id)
		return
	}
	if r.Method != http.MethodDelete {
		writeError(w, 405, "method not allowed")
		return
	}

	// Same-process delete: PRAGMA data_version won't bump on our own
	// connection, so we mark the cache dirty manually.
	defer s.markDBDirty()

	// Through the sharing layer, so a fact in a shared space is
	// retracted from every space the user can write (its readers drop
	// their copies) and the delete reaches the hosted root.
	res, err := sharing.NewPublisher().Delete([]string{id})
	if err != nil {
		retracted, _ := res.Notes()
		writeError(w, 500, strings.Join(append([]string{err.Error()}, retracted...), " "))
		return
	}
	if len(res.NotFound) > 0 {
		writeError(w, 404, "fact not found")
		return
	}
	if kept := res.Kept[id]; len(kept) > 0 {
		writeError(w, 409, fmt.Sprintf("still in %s, which you can only read — ask the space's owner to remove it", strings.Join(kept, ", ")))
		return
	}

	writeJSON(w, map[string]any{"deleted": id, "retracted_from": retractedSpaces(res)})
}

// factDetailJSON is one fact in full, for GET /api/facts/:id: everything
// the store holds about it, metadata included.
type factDetailJSON struct {
	ID          string            `json:"id"`
	Content     string            `json:"content"`
	Source      string            `json:"source"`
	Timestamp   string            `json:"timestamp"`
	Project     string            `json:"project,omitempty"`
	CallerUser  string            `json:"caller_user,omitempty"`
	CallerAgent string            `json:"caller_agent,omitempty"`
	OwnerUser   string            `json:"owner_user,omitempty"`
	Metadata    map[string]string `json:"metadata"`
}

// handleFactGet serves GET /api/facts/:id, the fact a cited source opens.
func (s *Server) handleFactGet(w http.ResponseWriter, id string) {
	memDB, closeMemDB, err := s.openMemDB()
	if err != nil {
		writeError(w, 500, err.Error())
		return
	}
	defer closeMemDB()
	f, err := memDB.Store.Get(types.FactID(id))
	if err != nil {
		writeError(w, 500, err.Error())
		return
	}
	if f == nil {
		writeError(w, 404, "fact not found")
		return
	}
	meta := f.Metadata
	if meta == nil {
		meta = map[string]string{}
	}
	writeJSON(w, factDetailJSON{
		ID:          string(f.ID),
		Content:     f.Content,
		Source:      string(f.Source),
		Timestamp:   f.Timestamp.Format(time.RFC3339),
		Project:     f.Project,
		CallerUser:  f.CallerUser,
		CallerAgent: f.CallerAgent,
		OwnerUser:   f.OwnerUser,
		Metadata:    meta,
	})
}

// handleFactSession serves GET /api/facts/:id/session?side=&limit=, the
// session around a fact as this machine's store holds it. A teammate's
// fact arrives without its session, so it has none here.
func (s *Server) handleFactSession(w http.ResponseWriter, r *http.Request, id string) {
	q := sharing.SessionQuery{Side: r.URL.Query().Get("side")}
	if q.Side != "" && q.Side != sharing.SessionBefore && q.Side != sharing.SessionAfter {
		writeError(w, 400, "side is before or after")
		return
	}
	if l := r.URL.Query().Get("limit"); l != "" {
		n, err := strconv.Atoi(l)
		if err != nil {
			writeError(w, 400, "limit is a number")
			return
		}
		q.Limit = n
	}
	memDB, closeMemDB, err := s.openMemDB()
	if err != nil {
		writeError(w, 500, err.Error())
		return
	}
	defer closeMemDB()
	f, err := memDB.Store.Get(types.FactID(id))
	if err != nil {
		writeError(w, 500, err.Error())
		return
	}
	if f == nil {
		writeError(w, 404, "fact not found")
		return
	}
	v, err := sharing.SessionAround(memDB.Store, *f, sharing.NewPublisher().SessionPlaceOf(memDB.Store, *f), q)
	if err != nil {
		writeError(w, 500, err.Error())
		return
	}
	writeJSON(w, v)
}

// handleFactsBulkDelete handles DELETE /api/facts?before=YYYY-MM-DD[&project=name]
// and DELETE /api/facts?project=name. At least one filter is required.
func (s *Server) handleFactsBulkDelete(w http.ResponseWriter, r *http.Request) {
	beforeStr := r.URL.Query().Get("before")
	project := r.URL.Query().Get("project")

	if beforeStr == "" && project == "" {
		writeError(w, 400, "requires ?before=YYYY-MM-DD or ?project=<name>")
		return
	}

	var before time.Time
	if beforeStr != "" {
		var err error
		if before, err = time.Parse(time.DateOnly, beforeStr); err != nil {
			writeError(w, 400, "before must be YYYY-MM-DD")
			return
		}
	}

	memDB, closeMemDB, err := s.openMemDB()
	if err != nil {
		writeError(w, 500, err.Error())
		return
	}
	var facts []types.Fact
	if beforeStr != "" {
		facts, err = memDB.Store.AllBefore(before, project)
	} else {
		facts, err = memDB.Store.AllByFilter(store.FactFilter{Project: project})
	}
	closeMemDB()
	if err != nil {
		writeError(w, 500, err.Error())
		return
	}
	defer s.markDBDirty()

	// Through the sharing layer, like the single-fact delete: shared
	// facts are retracted from every space the user can write, and the
	// delete reaches the hosted root.
	ids := make([]string, len(facts))
	for i, f := range facts {
		ids[i] = string(f.ID)
	}
	res, err := sharing.NewPublisher().Delete(ids)
	if err != nil {
		retracted, _ := res.Notes()
		writeError(w, 500, strings.Join(append([]string{err.Error()}, retracted...), " "))
		return
	}
	// not_found: matched facts another writer (a tab, the CLI) deleted
	// between the listing and the delete — gone either way, but counted
	// so deleted+kept+not_found always adds up to what was matched.
	writeJSON(w, map[string]any{
		"deleted":        len(res.Deleted),
		"kept":           len(res.Kept),
		"not_found":      len(res.NotFound),
		"retracted_from": retractedSpaces(res),
	})
}

func (s *Server) handleInsights(w http.ResponseWriter, r *http.Request) {
	project := s.resolveProject(r.URL.Query().Get("project"))
	days := 7
	if d := r.URL.Query().Get("days"); d != "" {
		fmt.Sscanf(d, "%d", &days)
	}
	if days < 1 || days > 365 {
		days = 7
	}

	st, err := s.openStore()
	if err != nil {
		writeError(w, 500, err.Error())
		return
	}
	defer st.Close()

	// Activity patterns (hour × day-of-week)
	hourCounts, err := st.FactsByHour(days, project)
	if err != nil {
		hourCounts = nil
	}

	// Growth by day and source
	daySource, err := st.FactsByDayAndSource(days, project)
	if err != nil {
		daySource = nil
	}
	// Reshape into per-day objects with user/llm/tool counts
	type growthDay struct {
		Date string `json:"date"`
		User int    `json:"user"`
		LLM  int    `json:"llm"`
		Tool int    `json:"tool"`
	}
	growthMap := make(map[string]*growthDay)
	for _, ds := range daySource {
		gd, ok := growthMap[ds.Date]
		if !ok {
			gd = &growthDay{Date: ds.Date}
			growthMap[ds.Date] = gd
		}
		switch types.Source(ds.Source) {
		case types.SourceUser:
			gd.User = ds.Count
		case types.SourceLLM:
			gd.LLM = ds.Count
		case types.SourceTool:
			gd.Tool = ds.Count
		}
	}
	var growth []growthDay
	for _, gd := range growthMap {
		growth = append(growth, *gd)
	}
	// Sort by date
	sort.Slice(growth, func(i, j int) bool { return growth[i].Date < growth[j].Date })

	// Tool usage — parse [ToolName] prefix from tool-source facts
	toolFacts, _ := st.FactsBySourceSince(days, types.SourceTool, project)
	toolCounts := make(map[string]int)
	for _, f := range toolFacts {
		if name := extractToolName(f.Content); name != "" {
			toolCounts[name]++
		}
	}
	type toolCount struct {
		Name  string `json:"name"`
		Count int    `json:"count"`
	}
	var tools []toolCount
	for name, count := range toolCounts {
		tools = append(tools, toolCount{Name: name, Count: count})
	}
	sort.Slice(tools, func(i, j int) bool { return tools[i].Count > tools[j].Count })

	// Recent questions — user-source facts containing '?'
	userFacts, _ := st.FactsBySourceSince(days, types.SourceUser, project)
	type questionItem struct {
		Content    string `json:"content"`
		Timestamp  string `json:"timestamp"`
		CallerUser string `json:"caller_user"`
	}
	var questions []questionItem
	for _, f := range userFacts {
		if len(f.Content) > 20 && strings.Contains(f.Content, "?") {
			q := f.Content
			if r := []rune(q); len(r) > 300 {
				q = string(r[:300]) + "…"
			}
			questions = append(questions, questionItem{
				Content:    q,
				Timestamp:  f.Timestamp.Format(time.RFC3339),
				CallerUser: f.CallerUser,
			})
			if len(questions) >= 15 {
				break
			}
		}
	}

	// Daily activity for contribution heatmap
	dailyActivity, _ := st.FactsByDay(days, project)

	writeJSON(w, map[string]any{
		"tools":            tools,
		"activity_pattern": hourCounts,
		"activity":         dailyActivity,
		"growth":           growth,
		"questions":        questions,
		"days":             days,
		"project_scope":    project,
	})
}

// insightRequest is the JSON body for POST /api/insights/* endpoints.
type insightRequest struct {
	Days       int    `json:"days"`
	Project    string `json:"project"`
	Regenerate bool   `json:"regenerate"`
}

func (s *Server) handleAccomplishments(w http.ResponseWriter, r *http.Request) {
	s.serveInsight(w, r, "accomplishments", []types.Source{types.SourceUser, types.SourceLLM}, accomplishmentsPrompt)
}

func (s *Server) handleOpenThreads(w http.ResponseWriter, r *http.Request) {
	s.serveInsight(w, r, "open-threads", []types.Source{types.SourceUser}, openThreadsPrompt)
}

func (s *Server) handleDecisions(w http.ResponseWriter, r *http.Request) {
	s.serveInsight(w, r, "decisions", []types.Source{types.SourceUser, types.SourceLLM}, decisionsPrompt)
}

func (s *Server) serveInsight(w http.ResponseWriter, r *http.Request, section string, sources []types.Source, buildPrompt func(string, string, int) string) {
	if r.Method != http.MethodPost {
		writeError(w, 405, "method not allowed")
		return
	}

	var req insightRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, 400, "invalid JSON body")
		return
	}
	if req.Days < 1 || req.Days > 365 {
		req.Days = 7
	}

	project := s.resolveProject(req.Project)

	// Check cache unless regenerate requested
	if !req.Regenerate {
		if ci, ok := s.cache.Get(project, section, req.Days, insightTTL(req.Days)); ok {
			writeJSON(w, map[string]any{
				"content":      ci.Content,
				"generated_at": ci.GeneratedAt,
				"fact_count":   ci.FactCount,
				"synthesis_ms": ci.SynthesisMs,
				"cached":       true,
			})
			return
		}
	}

	// Check LLM availability
	if s.qaLLM == nil || !s.qaLLM.CanGenerate() {
		writeError(w, 503, "QA LLM not configured — set SHMEM_QA_PROVIDER to enable insights")
		return
	}

	// Retrieve facts
	st, err := s.openStore()
	if err != nil {
		writeError(w, 500, err.Error())
		return
	}
	defer st.Close()

	var allFacts []types.Fact
	for _, src := range sources {
		facts, err := st.FactsBySourceSince(req.Days, src, project)
		if err != nil {
			// A scan error here means the per-source query itself
			// broke (e.g. schema drift). Surfacing it is far more
			// useful than silently degrading to "no facts found".
			writeError(w, 500, fmt.Sprintf("FactsBySourceSince(%s): %v", src, err))
			return
		}
		allFacts = append(allFacts, facts...)
	}

	if len(allFacts) == 0 {
		writeJSON(w, map[string]any{
			"content":    "No facts found for this time period.",
			"fact_count": 0,
			"cached":     false,
		})
		return
	}

	// Sort by timestamp and take most recent 50
	sort.Slice(allFacts, func(i, j int) bool {
		return allFacts[i].Timestamp.Before(allFacts[j].Timestamp)
	})
	if len(allFacts) > 50 {
		allFacts = allFacts[len(allFacts)-50:]
	}

	// Format and synthesize
	context := qa.FormatContextFor(allFacts, 0, dashboardAsker())
	today := time.Now().UTC().Format("2006/01/02")
	prompt := buildPrompt(context, today, req.Days)

	start := time.Now()
	completion, err := llm.CompleteOrGenerate(s.qaLLM, prompt)
	synthesisMs := float64(time.Since(start).Microseconds()) / 1000.0

	if err != nil {
		writeError(w, 500, fmt.Sprintf("LLM synthesis failed: %v", err))
		return
	}
	response := completion.Text + completion.TruncationNote()

	// Cache result
	ci := cachedInsight{
		GeneratedAt: time.Now().UTC().Format(time.RFC3339),
		Content:     response,
		FactCount:   len(allFacts),
		SynthesisMs: synthesisMs,
	}
	s.cache.Set(project, section, req.Days, ci)

	writeJSON(w, map[string]any{
		"content":      ci.Content,
		"generated_at": ci.GeneratedAt,
		"fact_count":   ci.FactCount,
		"synthesis_ms": ci.SynthesisMs,
		"cached":       false,
	})
}

// extractToolName parses the tool name from a "[ToolName] ..." formatted fact.
func extractToolName(content string) string {
	if len(content) < 3 || content[0] != '[' {
		return ""
	}
	end := strings.IndexByte(content, ']')
	if end < 2 {
		return ""
	}
	return content[1:end]
}

// factJSON is a JSON-friendly fact representation.
type factJSON struct {
	ID          string `json:"id"`
	Content     string `json:"content"`
	Source      string `json:"source"`
	Timestamp   string `json:"timestamp"`
	CallerUser  string `json:"caller_user"`
	CallerAgent string `json:"caller_agent"`
}

func factsToJSON(facts []types.Fact) []factJSON {
	result := make([]factJSON, 0, len(facts))
	for _, f := range facts {
		result = append(result, factJSON{
			ID:          string(f.ID),
			Content:     f.Content,
			Source:      string(f.Source),
			Timestamp:   f.Timestamp.Format(time.RFC3339),
			CallerUser:  f.CallerUser,
			CallerAgent: f.CallerAgent,
		})
	}
	return result
}

// retractedSpaces lists, sorted, the shared spaces a delete retracted
// facts from.
func retractedSpaces(res sharing.DeleteResult) []string {
	out := make([]string, 0, len(res.Retracted))
	for space := range res.Retracted {
		out = append(out, space)
	}
	sort.Strings(out)
	return out
}

// newDashboardRead starts the usage columns of a dashboard search's or
// ask's activity_log row; nil when usage recording is off. The dashboard
// is a person at a browser: no agent session to name.
func newDashboardRead(kind string) *usage.Read {
	if !usage.Enabled() {
		return nil
	}
	return &usage.Read{ID: usage.NewReadID(), Time: time.Now(), Kind: kind, Surface: usage.SurfaceDashboard,
		Agent: "dashboard", RequesterAgent: "dashboard"}
}

// finishDashboardRead stamps rec's total time and returns it, for
// FactStore.LogRead (nil stays nil: the plain row).
func finishDashboardRead(rec *usage.Read) *usage.Read {
	if rec != nil {
		rec.TotalMs = time.Since(rec.Time).Milliseconds()
	}
	return rec
}

// logDashboardRetrievals writes a recorded dashboard read's retrievals
// rows: what it returned, ranked, with the cited facts marked. The
// dashboard wrote no retrievals rows before the usage log, and writes
// none when usage recording is off or the store has no usage log.
func logDashboardRetrievals(st *store.FactStore, kind string, ids []string, query string, rec *usage.Read) {
	if rec == nil || !st.UsageLogReady() {
		return
	}
	_ = st.LogReadRetrievals(kind, ids, query, "", "dashboard", rec)
}

func readID(rec *usage.Read) string {
	if rec == nil {
		return ""
	}
	return rec.ID
}

// dashboardAsker lists the identities that mean "the person asking" for the
// dashboard's syntheses: the local author stamp, then the cached account.
func dashboardAsker() []string {
	return []string{os.Getenv("SHMEM_CALLER_USER"), sync.CachedAccount("")}
}
