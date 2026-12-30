// Package dashboard provides a local web dashboard for shmem data.
package dashboard

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/qa"
	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/sync"
	"github.com/second-moment-ai/shmem/internal/types"
	"github.com/second-moment-ai/shmem/internal/usage"
	"github.com/second-moment-ai/shmem/mcpserver"
)

// Server holds the dashboard HTTP server state.
type Server struct {
	mux        *http.ServeMux
	handler    http.Handler // mux behind guard (guard.go)
	token      string       // required to read or change memory (guard.go)
	session    string       // this run's sign-in cookie value (guard.go)
	routingLLM llm.LLM
	qaLLM      llm.LLM
	cache      *insightCache

	// dbCache holds the long-lived *MemoryDB so the dashboard doesn't
	// rebuild keyword + temporal indexes on every API request. The
	// disk-is-ground-truth contract still holds — db.Cache uses
	// SQLite's PRAGMA data_version to invalidate when a sibling
	// process writes (a CLI write, a shmem-mcp write, a hosted-mode
	// pull, etc.). nil when the path can't be opened at startup; the
	// fallback path re-opens uncached.
	dbCache *db.Cache
}

// localOperations are the /v1 operations the page calls.
var localOperations = []string{
	"account.get", "facts.get", "facts.session",
	"memories.ask", "memories.recall", "memories.delete", "memories.stats", "memories.sources",
	"projects.list", "shared_projects.list",
}

// NewServer creates a new dashboard server.
func NewServer(routingLLM, qaLLM llm.LLM) *Server {
	s := &Server{
		mux:        http.NewServeMux(),
		routingLLM: routingLLM,
		qaLLM:      qaLLM,
		cache:      newInsightCache(),
		token:      newToken(),
		session:    newToken(),
	}
	s.handler = s.guard(s.mux)

	// Best-effort: build the DB cache up front. A failure here
	// (missing data root, permissions, etc.) is non-fatal — the
	// per-handler openMemDB falls back to an uncached Open, which is
	// what the dashboard did before this cache existed.
	// It is the cache the /v1 operations read through, so the process
	// holds one index of the store, not two.
	if c, err := mcpserver.LocalDBCache(routingLLM); err == nil {
		s.dbCache = c
	} else {
		log.Printf("dashboard: DB cache init failed (%v); falling back to per-request Open", err)
	}

	// API routes
	// The store is read and changed through the same operations a
	// server offers at /v1, run here for this machine's own store.
	for pattern, h := range mcpserver.LocalAPI(routingLLM, "dashboard", usage.SurfaceDashboard, localOperations...) {
		s.mux.Handle(pattern, h)
	}
	// The insights tab has no operation behind it yet.
	s.mux.HandleFunc("/api/insights", s.handleInsights)
	s.mux.HandleFunc("/api/insights/accomplishments", s.handleAccomplishments)
	s.mux.HandleFunc("/api/insights/open-threads", s.handleOpenThreads)
	s.mux.HandleFunc("/api/insights/decisions", s.handleDecisions)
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
// "no project filter" — show data across all projects.
func (s *Server) resolveProject(explicit string) string {
	return explicit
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

// dashboardAsker lists the identities that mean "the person asking" for the
// dashboard's syntheses: the local author stamp, then the cached account.
func dashboardAsker() []string {
	return []string{os.Getenv("SHMEM_CALLER_USER"), sync.CachedAccount("")}
}
