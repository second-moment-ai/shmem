// Package mcpserver provides the shmem MCP server with tool functions.
//
// The tool functions are exported as plain Go functions so they can be tested
// directly without MCP infrastructure.
package mcpserver

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/second-moment-ai/shmem/internal/agentnote"
	"github.com/second-moment-ai/shmem/internal/config"
	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/ignore"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/notice"
	"github.com/second-moment-ai/shmem/internal/permissions"
	"github.com/second-moment-ai/shmem/internal/ping"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/qa"
	"github.com/second-moment-ai/shmem/internal/qasetup"
	"github.com/second-moment-ai/shmem/internal/readfact"
	"github.com/second-moment-ai/shmem/internal/remotedb"
	scopemode "github.com/second-moment-ai/shmem/internal/scope"
	"github.com/second-moment-ai/shmem/internal/sharing"
	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/sync"
	"github.com/second-moment-ai/shmem/internal/telemetry"
	"github.com/second-moment-ai/shmem/internal/timearg"
	"github.com/second-moment-ai/shmem/internal/types"
	"github.com/second-moment-ai/shmem/internal/update"
	"github.com/second-moment-ai/shmem/internal/usage"
	"github.com/second-moment-ai/shmem/internal/usagerec"
	"github.com/second-moment-ai/shmem/serverauth"
	"github.com/second-moment-ai/shmem/serverauth/accountdb"
	"github.com/second-moment-ai/shmem/serverauth/bearerauth"
	"github.com/second-moment-ai/shmem/serverauth/keysfile"
	"github.com/second-moment-ai/shmem/serverauth/oidcauth"
)

// --- LLM provider selection ---

// GetLLM creates an LLM based on environment variables.
// Uses the centralized registry in internal/llm.
func GetLLM() llm.LLM {
	// A machine whose account answers calls no model of its own, so there
	// is no provider to look for, or to warn about.
	if qasetup.Who() == qasetup.Account {
		return llm.NewMockLLM()
	}
	l, err := llm.NewLLMFromEnv()
	if err != nil {
		log.Printf("shmem: LLM unavailable (%v), falling back to MockLLM", err)
		return llm.NewMockLLM()
	}
	return l
}

// ValidateLLMConfig logs startup warnings if the QA LLM is misconfigured.
// Never fatal — add_memory/recall_memory should still work.
func ValidateLLMConfig() {
	resolved, _ := llm.FirstEnv(llm.QAProviderChain...)
	provider := strings.ToLower(resolved)

	switch provider {
	case "anthropic":
		if os.Getenv("SHMEM_ANTHROPIC_KEY") == "" && os.Getenv("ANTHROPIC_API_KEY") == "" {
			log.Printf("WARNING: QA provider is anthropic but no API key found")
			log.Printf("  ask_memory will not work until a key is configured")
			log.Printf("  Run 'shmem install' or add ANTHROPIC_API_KEY to %s", config.EnvFileLabel())
		}
	case "openai":
		if os.Getenv("SHMEM_OPENAI_API_KEY") == "" && os.Getenv("OPENAI_API_KEY") == "" {
			log.Printf("WARNING: QA provider is openai but no API key found")
			log.Printf("  Set SHMEM_OPENAI_API_KEY or OPENAI_API_KEY in %s", config.EnvFileLabel())
		}
	case "gemini":
		if os.Getenv("SHMEM_GEMINI_API_KEY") == "" && os.Getenv("GEMINI_API_KEY") == "" {
			log.Printf("WARNING: QA provider is gemini but no API key found")
			log.Printf("  Set SHMEM_GEMINI_API_KEY or GEMINI_API_KEY in %s", config.EnvFileLabel())
		}
	case "mock":
		log.Printf("INFO: QA provider is mock — ask_memory will not synthesize answers")
	case "ollama", "":
		baseURL := os.Getenv("SHMEM_OLLAMA_URL")
		if baseURL == "" {
			baseURL = "http://localhost:11434"
		}
		client := &http.Client{Timeout: 2 * time.Second}
		resp, err := client.Get(baseURL + "/api/tags")
		if err != nil {
			log.Printf("WARNING: Ollama not reachable at %s", baseURL)
			log.Printf("  ask_memory will not work until Ollama is running")
			log.Printf("  Start Ollama: ollama serve")
		} else {
			resp.Body.Close()
		}
	}
}

// SendHeartbeat sends a daily anonymous telemetry heartbeat, if the
// user has opted in. Best-effort — errors are silently ignored.
func SendHeartbeat(l llm.LLM) {
	// Due() subsumes the enabled check and additionally skips the
	// database open on startups that would be dropped by the 20h gate.
	if !telemetry.Due() {
		return
	}

	projectName := projects.GetCurrentProject()
	dbPath := projects.GetActiveDBPath()
	memDB, err := db.Open(dbPath, l, nil)
	if err != nil {
		return
	}
	defer memDB.Close()

	qaProvider, _ := llm.FirstEnv(llm.QAProviderChain...)
	qaModel, _ := llm.FirstEnv(llm.QAModelChain...)

	if latest := telemetry.Heartbeat(projectName, memDB.Store, qaProvider, qaModel); latest != "" {
		// Same request answered today's update check; cache it so the
		// CLI's notice and get_stats see it without a second call.
		update.RecordCheck(latest)
	}
}

// --- Request scoping (multi-tenant) ---

// RequestScope carries per-request overrides for path resolution.
// When Root is set, the user's data root replaces the global SHMEM_ROOT.
// When Project is set, it overrides SHMEM_PROJECT.
// Zero value falls through to env vars (backward compatible).
type RequestScope struct {
	Root    string // per-user data root (from auth token)
	User    string // authenticated user name (from auth token)
	Project string // per-request project (from tool param)
	// CrossUser is set by permission resolution when the request
	// targets another user's project; Owner then names that user.
	// Cross-user membership writes are conflict-checked under the
	// write lock — the server is the arbiter when two foreign
	// writers race.
	CrossUser bool
	Owner     string // owner of the resolved root (= User when not cross-user)
	// AllProjects asks a read to cover every project, whatever the
	// working directory's project or the environment's default is.
	AllProjects bool
	// Meta is the per-request metadata filter (from the tool's metadata
	// param): reads see only facts whose metadata matches it.
	Meta types.MetaFilter
	// Near is the project the caller asked from, when Project is empty: an
	// ask looks there first, as it does in a directory with a project
	// marker (see remotedb.NearProjectMeta).
	Near string
	// Reader is who made the request (callerFromRequest), recorded in
	// the read logs. It is distinct from the caller_user / caller_agent
	// tool arguments, which only filter which facts a read sees.
	Reader types.CallerIdentity
}

// readerIdentity is the identity a read is logged under: the request's
// Reader when the tool handler set one, else this process's identity
// (env vars), for direct callers that build a RequestScope themselves.
func readerIdentity(scope RequestScope) types.CallerIdentity {
	if scope.Reader != (types.CallerIdentity{}) {
		return scope.Reader
	}
	return GetCallerIdentity()
}

// scopeFromRequest builds a RequestScope from an MCP request's auth token.
func scopeFromRequest(request *mcp.CallToolRequest) RequestScope {
	if request == nil || request.Extra == nil || request.Extra.TokenInfo == nil {
		return RequestScope{}
	}
	id := serverauth.IdentityFromTokenInfo(request.Extra.TokenInfo)
	return RequestScope{Root: id.Root, User: id.User}
}

// --- Permissions ---

// Package-level state for cross-user project resolution. serverRoot is
// set once via SetServerRoot at startup; userRegistry is rebuilt from
// the auth Directory on every reload (see useDirectory), so
// adding/removing users does not require a shmem-mcp restart.
//
// userRegistry is an atomic.Pointer so the swap-on-reload is race-free
// against concurrent in-flight requests — each tool handler that needs
// it calls Load() exactly once and operates on the snapshot.
var (
	userRegistry atomic.Pointer[permissions.UserRegistry]
	serverRoot   string // shmem root directory (for groups.json)
)

// SetServerRoot sets the shmem root used to locate groups.json. Called
// once at startup; the value is constant for the life of the process.
// build names a build of shmem-mcp other than the standard one, for
// /health; see SetBuild.
var build atomic.Pointer[string]

// SetBuild names this build of shmem-mcp in /health's "build" field,
// for a build that wraps the standard program (see servermain), so
// an operator can tell it apart from the release binary of the same
// version. The standard build sets none, and /health omits the field.
func SetBuild(name string) { build.Store(&name) }

// oidcProvider adapts OIDC sign-in to the identity provider; nil means
// oidcauth.Standard. See SetOIDCProvider.
var oidcProvider oidcauth.Provider

// SetOIDCProvider sets the identity-provider adapter OIDC sign-in uses
// (when SHMEM_OAUTH_ISSUER enables it). Call before NewHTTPHandler.
// Builds of shmem-mcp for a specific identity provider set it from
// their main; the default follows the standards.
func SetOIDCProvider(p oidcauth.Provider) { oidcProvider = p }

// bearerProvider accepts an identity provider's opaque bearer tokens
// (API keys); nil means none. See SetBearerProvider.
var bearerProvider bearerauth.Provider

// SetBearerProvider has the HTTP transports accept p's tokens, each
// resolved to an account in auth.db as an OIDC sign-in is. Call before
// NewHTTPHandler.
func SetBearerProvider(p bearerauth.Provider) { bearerProvider = p }

// extraRoutes adds a build's own endpoints beside MCP. See
// SetExtraRoutes.
var extraRoutes func(accounts *accountdb.DB) map[string]http.Handler

// SetExtraRoutes adds endpoints beside MCP (pattern → handler), each
// enforcing its own auth. fn is called once, with the account database
// when one is open (OIDC or a bearer provider is configured and auth.db
// opened), else nil, which fn must handle. The paths /health, /ready and
// /v1/ping are reserved: claiming one, with any method, panics (see
// CheckRoutes). Call before NewHTTPHandler.
func SetExtraRoutes(fn func(accounts *accountdb.DB) map[string]http.Handler) {
	extraRoutes = fn
}

func SetServerRoot(root string) {
	serverRoot = root
}

// rebuildUserRegistry atomically swaps the package-level userRegistry
// for a fresh one built from the given user → root map.
func rebuildUserRegistry(users map[string]string) {
	userRegistry.Store(permissions.NewUserRegistry(users))
}

// useDirectory points cross-user resolution (share_project,
// list_shared_projects, members_of_group, etc.) at dir, so it sees the
// same set of users as the auth path. Builds the registry now; the
// caller arranges for refresh to be called whenever dir changes.
func useDirectory(dir serverauth.Directory) (refresh func()) {
	refresh = func() { rebuildUserRegistry(dir.Users()) }
	refresh()
	return refresh
}

// callerPermsOn resolves a (possibly cross-user) project reference and
// returns the permission letters the caller holds on it: "rw" for own
// projects, STDIO mode, and project owners; the union of the caller's
// group grants for cross-user references. Rewrites scope.Root /
// scope.Project (and sets scope.CrossUser / scope.Owner) for
// cross-user references.
func callerPermsOn(scope *RequestScope) (string, error) {
	// STDIO mode or no user — skip all checks (backward compat).
	if scope.User == "" {
		return permissions.PermRW, nil
	}
	scope.Owner = scope.User

	project := scope.Project
	if project == "" {
		return permissions.PermRW, nil // own default project
	}

	owner, projectName, isCrossUser := permissions.ParseProjectRef(project)
	if !isCrossUser {
		return permissions.PermRW, nil // own project
	}
	// The project half becomes a path under the owner's root and the
	// filter on every read, so it must be one project's tag: an empty
	// one would mean "no filter", and a path could leave the owner's
	// projects dir.
	if !isProjectTag(projectName) {
		return "", fmt.Errorf("%w: %q is not an owner/project reference", permissions.ErrPermissionDenied, project)
	}

	// Another account's reference gets one answer for every refusal:
	// telling "no such account" from "no such project" from "not shared
	// with you" would let any account list who and what exists.
	foreign := owner != scope.User
	noAccess := fmt.Errorf("%w: no access to %q (it doesn't exist, or isn't shared with you)", permissions.ErrPermissionDenied, project)

	// The default project holds everything captured outside a project,
	// so it is never shared (share_project refuses it); a grant left on
	// it from before is not honored.
	if foreign && projectName == projects.DefaultProject {
		return "", noAccess
	}

	// Resolve cross-user project path. Snapshot once; a reload mid-call
	// shouldn't tear the read.
	reg := userRegistry.Load()
	if reg == nil {
		return "", fmt.Errorf("%w: no user registry configured", permissions.ErrPermissionDenied)
	}
	ownerRoot := reg.LookupRoot(owner)
	if ownerRoot == "" {
		if foreign {
			return "", noAccess
		}
		return "", fmt.Errorf("%w: unknown user %q", permissions.ErrPermissionDenied, owner)
	}

	projectPath := filepath.Join(ownerRoot, "projects", projectName)
	if _, err := os.Stat(projectPath); os.IsNotExist(err) {
		if foreign {
			return "", noAccess
		}
		return "", fmt.Errorf("%w: project %q not found", permissions.ErrPermissionDenied, project)
	}

	granted := permissions.PermRW
	if owner != scope.User {
		var err error
		granted, err = permissions.GrantedPerms(serverRoot, projectPath, scope.User)
		if err != nil {
			return "", err
		}
		if granted == "" {
			return "", noAccess
		}
	}

	// Rewrite scope to point at the owner's project directory.
	scope.Root = ownerRoot
	scope.Project = projectName
	scope.CrossUser = owner != scope.User
	scope.Owner = owner
	return granted, nil
}

// checkPermission verifies access for cross-user project references.
// Returns nil for own projects, STDIO mode, and authorized cross-user access.
// Populates scope.Root and scope.Project for cross-user references.
func checkPermission(scope *RequestScope, requiredPerm string) error {
	granted, err := callerPermsOn(scope)
	if err != nil {
		return err
	}
	if scope.CrossUser {
		scope.Meta = fenceMetaFilter(scope.Meta)
	}
	if !permissions.PermsAllow(granted, requiredPerm) {
		if requiredPerm == permissions.PermWrite {
			return permissions.ReadOnlyError(granted)
		}
		return fmt.Errorf("%w: your grant (%s) does not allow %q", permissions.ErrPermissionDenied, granted, requiredPerm)
	}
	return nil
}

// --- Path resolution ---

// GetDBPath returns the path to the unified shmem database.
//
// Priority:
//  1. SHMEM_DB_PATH env var (explicit override; advanced).
//  2. ~/.shmem/db (the unified DB).
//
// In the unified-memory model the DB path no longer depends on the
// current project — the project is a column on each fact, not a
// directory partition. SHMEM_PROJECT continues to be honored as the
// project TAG for writes (canonical for MCP server config in
// .mcp.json), but does not change which file is opened.
func GetDBPath() (string, error) {
	return GetDBPathScoped(RequestScope{})
}

// GetDBPathScoped returns the DB path, using scope overrides when available.
//
// When scope.Root is set (cross-user access), resolves the unified DB
// inside that user's data root: <scope.Root>/db. When SHMEM_DB_PATH
// is set, it wins. scope.Project does NOT change the path — it's a
// tag, applied at write time and as a filter at read time.
func GetDBPathScoped(scope RequestScope) (string, error) {
	if scope.Root == "" {
		if explicit := projects.DBPathOverride(); explicit != "" {
			return explicit, nil
		}
		return projects.GetActiveDBPath(), nil
	}
	// Cross-user: open the owner's unified DB at <root>/db.
	// Auto-create the directory; the FactStore creates the SQLite file lazily.
	dbPath := filepath.Join(scope.Root, "db")
	if _, err := os.Stat(dbPath); os.IsNotExist(err) {
		if err := os.MkdirAll(filepath.Join(dbPath, "facts"), 0700); err != nil {
			return "", fmt.Errorf("auto-create user unified db: %w", err)
		}
	}
	return dbPath, nil
}

// ResolveProjectTagScoped returns the project name to apply as a tag on
// writes and as a filter on reads. scope.Project (from the MCP tool
// param) wins; otherwise falls back to the env-resolved tag (marker
// walk-up → SHMEM_DEFAULT_PROJECT → SHMEM_PROJECT, which is the
// canonical config mechanism for MCP server instances).
// captureFilters is the .shmemignore matcher for a write in scope: the
// writing account's own per-tag and global rules, then the built-in
// credential rules. It reads the account's root, not the process's, so
// on a multi-account server each account's rules apply to its own
// writes. Rules that fail to load fall back to the built-in set alone,
// so a broken file never means an unfiltered write.
func captureFilters(scope RequestScope, projectTag string) *ignore.Matcher {
	tag := projectTag
	if scope.CrossUser {
		tag = "" // the target project's name belongs to its owner
	}
	m, err := ignore.LoadForProjectTagIn(accountRoot(scope), tag)
	if err != nil {
		log.Printf("shmem: .shmemignore unavailable, applying built-in rules only: %v", err)
		return ignore.Builtin()
	}
	return m
}

func ResolveProjectTagScoped(scope RequestScope) string {
	if scope.Project != "" {
		return scope.Project
	}
	return projects.GetCurrentProject()
}

// errOutOfScope refuses a write that scoped mode keeps out.
var errOutOfScope = errors.New("shmem is in scoped mode on this machine, and this write is not in a project on its list. To add the project in this folder: shmem init")

// writeProjectTag is ResolveProjectTagScoped for a write. On this
// machine's own store in scoped mode (internal/scope), the write has to
// land in a project on the list: the one named, or the one whose folder
// the server runs in. A server holding accounts' stores is not a
// machine anyone captures on, so its writes are not checked here.
func writeProjectTag(scope RequestScope) (string, error) {
	if scope.Root != "" || scope.User != "" {
		return ResolveProjectTagScoped(scope), nil
	}
	sc := scopemode.Load()
	if !sc.Scoped {
		return ResolveProjectTagScoped(scope), nil
	}
	if scope.Project != "" {
		if !scopedProjectAllowed(sc, scope.Project) {
			return "", errOutOfScope
		}
		return scope.Project, nil
	}
	wd, _ := os.Getwd()
	name, ok := sc.Match(wd)
	if !ok {
		return "", errOutOfScope
	}
	return name, nil
}

// scopedProjectAllowed reports whether a write that names project may
// go ahead in scoped mode: a project on the list, or another account's
// (OWNER/NAME), which sharing governs.
func scopedProjectAllowed(sc scopemode.State, project string) bool {
	return strings.Contains(project, "/") || sc.Has(project)
}

// --- Storage lifecycle (disk is ground truth) ---

// LoadDB loads a MemoryDB from the current project path.
// Called on every operation — no in-memory cache.
func LoadDB(l llm.LLM) (*db.MemoryDB, string, error) {
	return LoadDBScoped(l, RequestScope{})
}

// LoadDBScoped loads a MemoryDB using scoped path resolution.
func LoadDBScoped(l llm.LLM, scope RequestScope) (*db.MemoryDB, string, error) {
	path, err := GetDBPathScoped(scope)
	if err != nil {
		return nil, "", fmt.Errorf("failed to resolve project path: %w — check SHMEM_PROJECT is set correctly and run 'shmem admin status' to list projects", err)
	}

	memDB, err := db.Open(path, l, nil)
	if err != nil {
		return nil, "", fmt.Errorf("failed to open memory database at %s: %w — check file permissions and that the directory is not corrupted", path, err)
	}

	return memDB, path, nil
}

// --- Caller identity ---

// GetCallerIdentity returns the caller identity from env vars.
func GetCallerIdentity() types.CallerIdentity {
	return types.CallerIdentity{
		User:  os.Getenv("SHMEM_CALLER_USER"),
		Agent: os.Getenv("SHMEM_CALLER_AGENT"),
	}
}

// MatchesCaller checks if a fact's caller fields match the given filters.
func MatchesCaller(fact types.Fact, callerUser, callerAgent string) bool {
	if callerUser != "" && fact.CallerUser != callerUser {
		return false
	}
	if callerAgent != "" && fact.CallerAgent != callerAgent {
		return false
	}
	return true
}

// --- Tool implementations ---

// parseTimeRef reads a since, before or now argument (see timearg); ""
// is the zero time.
func parseTimeRef(s string) (time.Time, error) {
	if s == "" {
		return time.Time{}, nil
	}
	return timearg.Parse(s, time.Now(), time.UTC)
}

// timeArgText is the shared wording for a time argument in a tool's
// description; struct-tag schemas spell it out (TestTimeArgSchemas).
const timeArgText = timearg.Formats + ". " + timearg.ZoneNote

// Input errors the memory operations report as invalid (see
// classifyMemory). Each is wrapped where it's returned, so the message
// reads as before. A bad time argument is timearg's own.
var (
	errBadTimeRef    = timearg.ErrBadTime
	errEmptyFact     = errors.New("fact content is empty")
	errInvalidFactID = errors.New("invalid fact id")
	errNoFactIDs     = errors.New("no fact IDs provided")
)

// RecallMemory recalls facts from memory relevant to a query.
func RecallMemory(l llm.LLM, scope RequestScope, query string, maxFacts int, tokenBudget int, maxFactTokens int, since, before string, callerUser, callerAgent string) (string, error) {
	return recallMemory(nil, l, scope, query, maxFacts, tokenBudget, maxFactTokens, since, before, callerUser, callerAgent)
}

// recallMemory is RecallMemory filling rec, when non-nil, with what the
// read's activity_log row records (project, counts, timing, abstain
// reason) and logging it with its retrievals rows.
func recallMemory(rec *usage.Read, l llm.LLM, scope RequestScope, query string, maxFacts int, tokenBudget int, maxFactTokens int, since, before string, callerUser, callerAgent string) (string, error) {
	text, _, err := recallFacts(rec, l, scope, query, maxFacts, tokenBudget, maxFactTokens, since, before, callerUser, callerAgent)
	return text, err
}

// recallFacts is recallMemory with the facts it found beside the text
// that lists them, whole (the text truncates a long one).
func recallFacts(rec *usage.Read, l llm.LLM, scope RequestScope, query string, maxFacts int, tokenBudget int, maxFactTokens int, since, before string, callerUser, callerAgent string) (string, []types.Fact, error) {
	if rec == nil {
		rec = &usage.Read{}
	}
	// Apply defaults
	if tokenBudget <= 0 {
		tokenBudget = DefaultMaxResultTokens
	}
	if maxFactTokens <= 0 {
		maxFactTokens = DefaultMaxFactTokens
	}

	// Read path — borrow the cached *MemoryDB. Do NOT Close it (the
	// cache owns its lifecycle). External writers bump
	// PRAGMA data_version, which Get() observes and reloads on.
	memDB, _, release, err := cachedDB(l, scope)
	if err != nil {
		return "", nil, err
	}
	defer release()

	// Activity logging via defer: every recall_memory call gets
	// logged, regardless of outcome. Mirrors the CLI fix —
	// pre-instrumentation, ~73% of real reaches went unrecorded
	// because LogActivity sat after the success-only return.
	// Logged under the reader, not the caller filter arguments.
	reader := readerIdentity(scope)
	status := "attempted"
	// No query is a look at the latest facts, newest first: nothing to
	// rank, and not a reach for memory, so it isn't logged as a read.
	browse := strings.TrimSpace(query) == ""
	if browse {
		// With no row logged, there is no read for an id to name.
		rec.ID = ""
	}
	defer func() {
		if browse {
			return
		}
		logRead(memDB.Store, scope, "recall", status, reader, rec)
		if status == "succeeded" {
			telemetry.Activation(telemetry.MilestoneFirstRead)
		}
	}()

	// Parse time filters
	var recallOpts []db.RecallOptions
	sinceTime, err := parseTimeRef(since)
	if err != nil {
		status = "failed"
		return "", nil, fmt.Errorf("since: %w", err)
	}
	beforeTime, err := parseTimeRef(before)
	if err != nil {
		status = "failed"
		return "", nil, fmt.Errorf("before: %w", err)
	}
	// Post-retrieval filters. Project filter precedence (mirrors the CLI
	// in cli/scoping.go): explicit scope.Project → cwd .shmem/project
	// marker → SHMEM_DEFAULT_PROJECT env → "" (no project filter).
	// SHMEM_DEFAULT_PROJECT=ALL disables the cwd/env auto-default.
	wantProject, autoScoped := effectiveProject(scope)
	sets := loadProjectSets(memDB.Store, wantProject, autoScoped)
	inScope := inProjectScope(scope, sets)
	applyFilters := func(in []types.Fact, project string) []types.Fact {
		if project == "" && callerUser == "" && callerAgent == "" {
			return in
		}
		out := make([]types.Fact, 0, len(in))
		for _, f := range in {
			if project != "" && !inScope(f, project) {
				continue
			}
			if !MatchesCaller(f, callerUser, callerAgent) {
				continue
			}
			out = append(out, f)
		}
		return out
	}

	opt := db.RecallOptions{Since: sinceTime, Before: beforeTime, Meta: scope.Meta}
	// A project or caller asked for by name is cut inside Recall, before
	// its count and token budget, so a match ranked below the cut in the
	// whole store is still found. A project taken from the directory is
	// cut afterwards, as it always was: that read ranks the whole store
	// and can broaden to it.
	if !autoScoped && (wantProject != "" || callerUser != "" || callerAgent != "") {
		opt.Keep = func(f types.Fact) bool { return len(applyFilters([]types.Fact{f}, wantProject)) == 1 }
	}
	if !sinceTime.IsZero() || !beforeTime.IsZero() || !scope.Meta.IsZero() || opt.Keep != nil {
		recallOpts = append(recallOpts, opt)
	}

	if maxFacts > maxRecallFacts {
		maxFacts = maxRecallFacts
	}
	retrievalStart := time.Now()
	result := types.RecallResult{Query: query}
	if !browse {
		result, err = memDB.Recall(query, maxFacts, tokenBudget, recallOpts...)
		rec.RetrievalMs = usage.Ms(time.Since(retrievalStart).Milliseconds())
		if err != nil {
			status = "failed"
			return "", nil, fmt.Errorf("recall failed: %w", err)
		}
	}

	var filtered []types.Fact
	broadenedFrom := ""
	if browse {
		// The store cuts by time and, for a project asked for by name, by
		// membership: the project's own facts and the membership-less ones
		// account-wide memory is among. A project taken from the directory
		// also covers its joined spaces, which the store can't name, so
		// that read is cut here alone.
		window := store.LatestWindow{Since: sinceTime, Before: beforeTime}
		if wantProject != "" && !autoScoped {
			window.Projects = []string{wantProject, projects.DefaultProject}
		}
		noReads := readfact.Excluded(scope.Meta)
		latest := func(project string) ([]types.Fact, error) {
			return latestFacts(memDB.Store, maxFacts, window, func(in []types.Fact) []types.Fact {
				kept := make([]types.Fact, 0, len(in))
				for _, f := range in {
					// An agent's earlier reads of memory are left out, as
					// Recall leaves them out, unless the filter asks for them.
					if !noReads.IsZero() && noReads.Matches(f.Metadata) {
						continue
					}
					if !scope.Meta.IsZero() && !scope.Meta.Matches(f.Metadata) {
						continue
					}
					kept = append(kept, f)
				}
				return applyFilters(kept, project)
			})
		}
		filtered, err = latest(wantProject)
		// As a ranked read does, a project taken from the directory that
		// has nothing of its own broadens to every project.
		if err == nil && autoScoped && noProjectHits(filtered, sets, wantProject) {
			broadenedFrom = wantProject
			filtered, err = latest("")
		}
		rec.RetrievalMs = usage.Ms(time.Since(retrievalStart).Milliseconds())
		if err != nil {
			return "", nil, fmt.Errorf("recall failed: %w", err)
		}
		// The newest facts that fit the token budget, and always one.
		result.TokenBudget = tokenBudget
		for i, f := range filtered {
			if n := f.TokenCount(); i > 0 && result.TokensUsed+n > tokenBudget {
				filtered = filtered[:i]
				break
			} else {
				result.TokensUsed += n
			}
		}
	} else {
		filtered = applyFilters(result.Facts, wantProject)
	}

	// Auto-broaden: if the cwd-driven auto-scope kept nothing from the
	// project itself (only account-wide memory, or nothing), retry without the project filter and prepend a one-line note so
	// the calling agent can tell its user what scope it ended up using.
	if !browse && autoScoped && noProjectHits(filtered, sets, wantProject) {
		broadenedFrom = wantProject
		filtered = applyFilters(result.Facts, "")
	}
	result.Facts = filtered
	rec.Project = wantProject
	if broadenedFrom != "" {
		rec.Project = ""
	}
	usagerec.Recall(rec, result.Facts)

	if len(result.Facts) == 0 {
		status = "no_facts"
		if accountIsEmpty(scope, memDB) {
			return emptyAccountAnswer(), nil, nil
		}
		// A miss on a populated store is ordinary and stays quiet; a miss
		// on an empty store that has legacy per-project databases beside
		// it is an unmigrated install, and the agent should be told so
		// rather than reporting "no memories" forever.
		if n, lenErr := memDB.Len(); lenErr == nil {
			if hint := legacyMigrationNotice(n); hint != "" {
				return "No relevant memories found.\n\n" + hint, nil, nil
			}
		}
		return "No relevant memories found.", nil, nil
	}
	status = "succeeded"

	// Per-fact retrieval telemetry. One row per fact returned.
	// Strict superset of activity_log: tells us which facts shmem
	// actually surfaced, not just that a recall happened. Best-effort —
	// a telemetry-write failure must not break the user's read.
	{
		ids := make([]string, 0, len(result.Facts))
		for _, f := range result.Facts {
			ids = append(ids, string(f.ID))
		}
		if !browse {
			logReadRetrievals(memDB.Store, scope, "recall", ids, query, reader, rec)
		}
	}

	// Build header
	headerParts := []string{fmt.Sprintf("Found %d memories", len(result.Facts))}
	if result.TokenBudget > 0 {
		utilization := result.TokenUtilization() * 100
		headerParts = append(headerParts,
			fmt.Sprintf("%d/%d tokens (%.0f%%)", result.TokensUsed, result.TokenBudget, utilization))
	}

	var lines []string
	if broadenedFrom != "" {
		lines = append(lines, fmt.Sprintf("(no facts in project=%s — broadened to all projects)\n", broadenedFrom))
	}
	if len(headerParts) > 1 {
		lines = append(lines, fmt.Sprintf("%s (%s):", headerParts[0], strings.Join(headerParts[1:], ", ")))
	} else {
		lines = append(lines, headerParts[0]+":")
	}

	maxFactChars := int(float64(maxFactTokens) * 3.5) // reverse of EstimateTokens
	others := othersLabel(scope, namesFor(scope), result.Facts)
	for i, fact := range result.Facts {
		ts := fact.Timestamp.Format("2006-01-02 15:04")
		content := fact.Content
		if len(content) > maxFactChars {
			content = content[:maxFactChars] + " ...[truncated]"
		}
		lines = append(lines, fmt.Sprintf("\n%d. [%s] (%s) %s", i+1, ts, others(fact), content))
	}

	return strings.Join(lines, "\n"), result.Facts, nil
}

// maxRecallFacts is the most facts one recall returns, whatever the
// caller asks for.
const maxRecallFacts = 10000

// latestScanLimit is the most facts latestFacts reads from the store
// looking for ones its filter keeps.
const latestScanLimit = 50000

// latestFacts returns the newest max facts in window that keep lets
// through, newest first. keep covers what the store can't cut by, so it
// reads a widening run of the newest facts until enough survive, the
// window runs out, or it has read latestScanLimit.
func latestFacts(st *store.FactStore, max int, window store.LatestWindow, keep func([]types.Fact) []types.Fact) ([]types.Fact, error) {
	if max <= 0 {
		max = 20
	}
	if max > maxRecallFacts {
		max = maxRecallFacts
	}
	for n := max * 4; ; n *= 8 {
		if n > latestScanLimit {
			n = latestScanLimit
		}
		pool, err := st.LatestFacts(n, window)
		if err != nil {
			return nil, err
		}
		kept := keep(pool)
		if len(kept) >= max {
			return kept[:max], nil
		}
		if len(pool) < n || n >= latestScanLimit {
			return kept, nil
		}
	}
}

// othersLabel returns how recall labels a fact: its source, plus whose
// memory it is when that isn't the caller's. A shared fact's "the user"
// otherwise reads as the caller: a teammate's "User leads the launch"
// recalled as the caller's own. With no caller identity known, nothing
// can be told apart, and facts carry their source alone. Names are
// shown as qa.ShownNames shows them across the caller and everyone in
// facts, so two people sharing a name, or one named like the caller,
// stay apart.
func othersLabel(scope RequestScope, names func(string) string, facts []types.Fact) func(types.Fact) string {
	self := make(map[string]bool)
	var people []string
	for _, id := range askerIdentities(scope) {
		if id != "" && !self[id] {
			self[id] = true
			people = append(people, id)
		}
	}
	seen := make(map[string]bool)
	for _, f := range facts {
		if p := f.Person(); p != "" && !self[p] && !seen[p] {
			seen[p] = true
			people = append(people, p)
		}
	}
	shown := qa.ShownNames(people, names)
	return func(f types.Fact) string {
		if p := f.Person(); len(self) > 0 && p != "" && !self[p] {
			if n := shown[p]; n != "" {
				p = n
			}
			return fmt.Sprintf("%s, from %s", f.Source, p)
		}
		return string(f.Source)
	}
}

// MaxFactSize is the maximum allowed size for a single fact (1MB).
// Shared with the local write path and pending queue via types.MaxFactSize
// so clients never accept or enqueue what the server will reject.
const MaxFactSize = types.MaxFactSize

// AddMemory stores a new memory with the given caller identity.
func AddMemory(l llm.LLM, scope RequestScope, content string, source string, identity types.CallerIdentity) (string, error) {
	return AddMemoryFull(l, scope, content, source, identity, nil, "", "", time.Time{})
}

// AddMemoryFull is the full-surface write path. It accepts an optional
// dedupKey (for hosted-mode idempotent replay) and an optional
// timestamp (for replay of facts that were originally written some
// time ago, e.g. from a pending queue). Both empty fall through to
// today's behavior — a fresh insert with server-now timestamp and
// no idempotency check.
//
// When dedupKey is non-empty AND a fact with that key already exists,
// writerDedupKey is the dedup key a write is stored and matched under.
// Dedup keys are unique across the store, and gateway keys hash the
// speaker and text, so another account writing into a shared project
// could otherwise test whether the owner holds a given fact anywhere:
// a hit answers "already stored", a collision fails. Namespacing a
// cross-user writer's key by their account keeps their retries
// idempotent while the owner's keys stay out of reach.
func writerDedupKey(scope RequestScope, key string) string {
	if key == "" || !scope.CrossUser {
		return key
	}
	return "xu:" + scope.User + ":" + key
}

// AddMemoryFull is a no-op write: it returns a "Memory already stored"
// message containing the existing fact's ID. Callers retrying queued
// writes get a stable success either way.
// A non-empty factID preserves the client's fact identity: a fact keeps
// ONE id across every database it reaches (replication never re-mints).
// When a fact with that id already exists, the write is a no-op success.
func AddMemoryFull(l llm.LLM, scope RequestScope, content string, source string, identity types.CallerIdentity, clientMeta map[string]string, factID, dedupKey string, ts time.Time) (string, error) {
	if strings.TrimSpace(content) == "" {
		return "", errEmptyFact
	}
	if err := types.CheckFactSize(content); err != nil {
		return "", err
	}
	if factID != "" && !types.ValidFactID(factID) {
		return "", fmt.Errorf("%w %q", errInvalidFactID, factID)
	}

	src := types.ParseSource(source)

	// Client-supplied metadata (kind, title, event markers, …) survives
	// replication — the sharing data plane depends on these. The caller
	// has already applied the metadata key registry (types.CheckClientMeta,
	// unless the write replicates a stored fact); identity and the replica
	// marker are server-stamped even then (types.ServerOnlyMetaKey).
	var meta map[string]string
	if len(clientMeta) > 0 {
		meta = make(map[string]string, len(clientMeta)+2)
		for k, v := range clientMeta {
			if types.ServerOnlyMetaKey(k) {
				continue
			}
			if scope.CrossUser && !store.TravelsEntry(k, v) {
				continue // the writer's bookkeeping stays out of another user's root
			}
			meta[k] = v
		}
	}
	if identity.User != "" || identity.Agent != "" {
		if meta == nil {
			meta = make(map[string]string)
		}
		if identity.User != "" {
			meta["caller_user"] = identity.User
		}
		if identity.Agent != "" {
			meta["caller_agent"] = identity.Agent
		}
	}
	authorAgent := adoptAuthorAgent(meta)

	projectTag, err := writeProjectTag(scope)
	if err != nil {
		return "", err
	}
	dedupKey = writerDedupKey(scope, dedupKey)

	// Apply the writing account's .shmemignore rules plus the built-in
	// credential rules.
	filtered, fErr := captureFilters(scope, projectTag).Apply(content)
	if fErr != nil {
		return "Fact rejected by .shmemignore rule.", nil
	}
	if strings.TrimSpace(filtered) == "" {
		return "Fact empty after .shmemignore filtering.", nil
	}
	content = filtered

	var result string
	var queued bool
	err = withWriteLockScoped(scope, func() error {
		// Write path — borrow the cached DB and mark dirty on return
		// so the next read reloads. Same-connection writes don't bump
		// PRAGMA data_version, so the explicit MarkDirty is required.
		memDB, path, release, err := cachedDB(l, scope)
		if err != nil {
			return err
		}
		defer release()
		defer markCacheDirty(path)

		// Idempotency check: if a fact with this dedup_key already
		// exists, return it instead of inserting a duplicate. Empty
		// dedup_key skips this check (the pure-agent path), so this
		// branch is only reached for hosted-sync replays.
		if dedupKey != "" {
			if existing, qErr := memDB.Store.FindByDedupKey(dedupKey); qErr == nil && existing != nil {
				relabelReplay(memDB.Store, existing, authorAgent, identity.User)
				result = fmt.Sprintf("Memory already stored (id=%s, dedup_key=%s).", existing.ID, dedupKey)
				return nil
			}
		}

		// Identity-preserving replication: same id, same fact. An
		// existing row is a replay — succeed without inserting.
		id := types.FactID(factID)
		if id != "" {
			if existing, qErr := memDB.Store.Get(id); qErr == nil && existing != nil {
				// Another account's write is a replay only of its own
				// fact; the owner's facts aren't its to confirm.
				if scope.CrossUser && existing.OwnerUser != scope.User {
					return fmt.Errorf("%w: fact id %s can't be written here", permissions.ErrPermissionDenied, id)
				}
				relabelReplay(memDB.Store, existing, authorAgent, identity.User)
				result = fmt.Sprintf("Memory already stored (id=%s).", existing.ID)
				return nil
			}
		} else {
			id = types.NewFactID()
		}

		factTime := ts
		if factTime.IsZero() {
			factTime = time.Now()
		}

		fact := types.Fact{
			ID:          id,
			Content:     content,
			Source:      src,
			Timestamp:   factTime,
			CallerUser:  meta["caller_user"],
			CallerAgent: meta["caller_agent"],
			Metadata:    meta,
			Project:     projectTag,
			DedupKey:    dedupKey,
		}
		insert := memDB.InsertFact
		if synced, closeSync := queueLocalWrites(scope, memDB); synced != nil {
			defer closeSync()
			insert, queued = synced.InsertFact, true
		}
		factID, err := insert(fact)
		if err != nil {
			return fmt.Errorf("failed to store memory: %w", err)
		}

		if err := memDB.Save(); err != nil {
			return fmt.Errorf("memory stored but failed to persist to disk: %w — the fact may be lost on restart", err)
		}

		dbLen, _ := memDB.Len()
		result = fmt.Sprintf("Memory stored (id=%s, facts=%d).", factID, dbLen)
		return nil
	})
	if queued {
		drainSoon()
	}
	return result, err
}

// adoptAuthorAgent labels a replicated write with the agent that captured
// it. A device syncs captures from several agents through one key, so the
// key's agent, stamped just before, would relabel them all. The stamp only
// survives on sync's replicate paths (types.CheckClientMeta drops it from an
// agent's own write), and the agent label gates no access.
//
// It returns the adopted agent, or "" when the write carried none.
func adoptAuthorAgent(meta map[string]string) string {
	a, ok := meta[types.AuthorAgentKey]
	if !ok {
		return ""
	}
	delete(meta, types.AuthorAgentKey)
	if a != "" {
		meta["caller_agent"] = a
	}
	return a
}

// relabelReplay repairs the agent label of a fact a sync push replays.
// Pushes from before author_agent existed stored every capture under the
// pushing key's agent; replaying them (shmem push --all) with the stamp
// fixes the label. Only the writing account's own fact is relabeled.
func relabelReplay(st *store.FactStore, existing *types.Fact, agent, user string) {
	if agent == "" || existing.CallerAgent == agent || existing.CallerUser != user {
		return
	}
	if _, err := st.SetCallerAgent(existing.ID, agent); err != nil {
		log.Printf("relabel %s: %v", existing.ID, err)
	}
}

// BatchAddInput is the request schema for the `add_memory_batch` and
// `replicate_memory_batch` tools — the bulk-insert path, which sync
// (a first upload, `shmem push --all`) reaches through the latter.
// Amortizes the expensive load-DB / save-DB round trips that dominate
// per-call latency on the single-add path; on a 14k-fact corpus this
// turns a ~30-min migration into ~30 seconds.
type BatchAddInput struct {
	Facts []BatchAddFact `json:"facts" jsonschema:"Facts to insert; each is stored on its own, so one failing does not undo the others"`
}

// BatchAddFact mirrors the relevant subset of AddInput. Caller
// fields stay absent (server stamps from auth, same as the
// single-add path).
type BatchAddFact struct {
	ID        string            `json:"id,omitempty"` // preserve client fact identity; empty = mint
	Content   string            `json:"content"`
	Source    string            `json:"source,omitempty"`
	Project   string            `json:"project,omitempty"`
	DedupKey  string            `json:"dedup_key,omitempty"`
	Timestamp string            `json:"timestamp,omitempty"`
	Metadata  map[string]string `json:"metadata,omitempty"` // as AddInput.Metadata
}

// BatchAddOutput is the structured response. Stored/Deduped/Skipped
// tally what happened to each input fact; the client uses the
// counts to compute progress + retry, not the per-fact ID list
// (which would balloon the payload for large batches).
type BatchAddOutput struct {
	Stored  int `json:"stored"`  // newly written
	Deduped int `json:"deduped"` // dedup_key matched an existing row
	Skipped int `json:"skipped"` // empty / oversized / shmemignore-filtered / not the writer's to store
	Failed  int `json:"failed"`  // server-side error mid-batch
}

// AddMemoryBatch inserts every fact in inputs under one flock + one
// LoadDBScoped + one Save. The per-fact overhead drops from
// "load-all-indexes + write-all-indexes" to just "index.Add(fact)",
// which is what makes bulk migration tractable.
//
// Per-fact semantics match AddMemoryFull: dedup_key check before
// insert, .shmemignore filtering, timestamp preservation, and the
// caller identity stamped on every fact. Failures
// on a single fact don't abort the batch — they're counted in
// out.Failed and the rest continue.
func AddMemoryBatch(l llm.LLM, scope RequestScope, inputs []BatchAddFact, identity types.CallerIdentity) (BatchAddOutput, error) {
	var out BatchAddOutput
	if len(inputs) == 0 {
		return out, nil
	}

	// In scoped mode a server running outside the listed folders has no
	// project of its own to write to, but a fact that names a listed
	// project still goes there: only the facts that name none are left
	// out, and the batch is refused when that is all of them.
	projectTag, err := writeProjectTag(scope)
	noDefault := false
	if errors.Is(err, errOutOfScope) && scope.Project == "" {
		for _, in := range inputs {
			if in.Project != "" {
				noDefault, err = true, nil
				break
			}
		}
	}
	if err != nil {
		return out, err
	}
	localScope := scopemode.State{}
	if scope.Root == "" && scope.User == "" {
		localScope = scopemode.Load()
	}
	matchers := map[string]*ignore.Matcher{}
	filtersFor := func(project string) *ignore.Matcher {
		m, ok := matchers[project]
		if !ok {
			m = captureFilters(scope, project)
			matchers[project] = m
		}
		return m
	}

	var queued bool
	err = withWriteLockScoped(scope, func() error {
		memDB, path, release, err := cachedDB(l, scope)
		if err != nil {
			return err
		}
		defer release()
		defer markCacheDirty(path)
		insert := memDB.InsertFact
		if synced, closeSync := queueLocalWrites(scope, memDB); synced != nil {
			defer closeSync()
			insert, queued = synced.InsertFact, true
		}

		for _, in := range inputs {
			content := in.Content
			if strings.TrimSpace(content) == "" {
				out.Skipped++
				continue
			}
			if len(content) > MaxFactSize {
				out.Skipped++
				continue
			}
			if localScope.Scoped && in.Project != "" && !scopedProjectAllowed(localScope, in.Project) {
				out.Skipped++
				continue
			}
			if noDefault && in.Project == "" {
				out.Skipped++
				continue
			}
			filtered, fErr := filtersFor(firstNonEmpty(in.Project, projectTag)).Apply(content)
			if fErr != nil || strings.TrimSpace(filtered) == "" {
				out.Skipped++
				continue
			}
			content = filtered

			// Idempotency: existing dedup_key wins. The whole point
			// of the migration retry story rides on this branch.
			in.DedupKey = writerDedupKey(scope, in.DedupKey)
			if in.DedupKey != "" {
				if existing, qErr := memDB.Store.FindByDedupKey(in.DedupKey); qErr == nil && existing != nil {
					relabelReplay(memDB.Store, existing, in.Metadata[types.AuthorAgentKey], identity.User)
					out.Deduped++
					continue
				}
			}

			factTime := time.Now()
			if in.Timestamp != "" {
				if parsed, perr := time.Parse(time.RFC3339Nano, in.Timestamp); perr == nil {
					factTime = parsed
				} else if parsed, perr := time.Parse(time.RFC3339, in.Timestamp); perr == nil {
					factTime = parsed
				}
			}

			// Identity-preserving replication: a valid client id is
			// kept; an existing row with that id is a replay.
			id := types.NewFactID()
			if in.ID != "" {
				if !types.ValidFactID(in.ID) {
					out.Skipped++
					continue
				}
				if existing, qErr := memDB.Store.Get(types.FactID(in.ID)); qErr == nil && existing != nil {
					// As in AddMemoryFull: another account's write is a
					// replay only of its own fact.
					if scope.CrossUser && existing.OwnerUser != scope.User {
						out.Skipped++
						continue
					}
					relabelReplay(memDB.Store, existing, in.Metadata[types.AuthorAgentKey], identity.User)
					out.Deduped++
					continue
				}
				id = types.FactID(in.ID)
			}

			var meta map[string]string
			if len(in.Metadata) > 0 {
				meta = make(map[string]string, len(in.Metadata)+2)
				for k, v := range in.Metadata {
					if types.ServerOnlyMetaKey(k) {
						continue // identity + the replica marker are server-only, never client-asserted
					}
					if scope.CrossUser && !store.TravelsEntry(k, v) {
						continue // the writer's bookkeeping stays out of another user's root
					}
					meta[k] = v
				}
			}
			if identity.User != "" || identity.Agent != "" {
				if meta == nil {
					meta = make(map[string]string, 2)
				}
				if identity.User != "" {
					meta["caller_user"] = identity.User
				}
				if identity.Agent != "" {
					meta["caller_agent"] = identity.Agent
				}
			}
			adoptAuthorAgent(meta)
			fact := types.Fact{
				ID:          id,
				Content:     content,
				Source:      types.ParseSource(in.Source),
				Timestamp:   factTime,
				CallerUser:  meta["caller_user"],
				CallerAgent: meta["caller_agent"],
				Project:     firstNonEmpty(in.Project, projectTag),
				DedupKey:    in.DedupKey,
				Metadata:    meta,
			}
			if _, ierr := insert(fact); ierr != nil {
				out.Failed++
				continue
			}
			out.Stored++
		}

		// One Save covers the whole batch. This is the win.
		if err := memDB.Save(); err != nil {
			return fmt.Errorf("batch stored but failed to persist: %w", err)
		}
		return nil
	})
	if queued && out.Stored > 0 {
		drainSoon()
	}
	return out, err
}

// firstNonEmpty returns its first non-empty argument. Tiny helper
// for the per-fact project-tag resolution in AddMemoryBatch.
func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// ListFactsSince returns facts for a hosted-mode client's sync pull.
// The structured response (ListFactsSinceOutput) round-trips through
// the MCP tool result's StructuredContent so clients get typed Fact
// values without parsing free-form text.
//
// With afterSeq nil it pages by fact timestamp: facts stamped in a
// later second than since, NextSince echoing the last one's timestamp.
// With afterSeq set it pages by arrival (FactStore.FactsArrivedAfter):
// facts this server received after that cursor, in arrival order, with
// since only a floor on their timestamps, and NextSeq the cursor for
// the next call. Fact timestamps are set by the writing machine's
// clock, so only the arrival cursor is safe against clock skew and
// against facts that share a timestamp.
//
// limit caps the batch size — server-side hardcap is 5000, default
// 1000. The HasMore flag signals there are more facts after the last
// one returned.
func ListFactsSince(l llm.LLM, scope RequestScope, since string, afterSeq *int64, limit int) (ListFactsSinceOutput, error) {
	var out ListFactsSinceOutput
	if strings.TrimSpace(since) == "" {
		return out, fmt.Errorf("since timestamp required")
	}
	cutoff, err := time.Parse(time.RFC3339Nano, since)
	if err != nil {
		// Allow plain RFC3339 too for callers that don't include nanos.
		cutoff, err = time.Parse(time.RFC3339, since)
		if err != nil {
			return out, fmt.Errorf("parse since timestamp %q: %w", since, err)
		}
	}
	if limit <= 0 {
		limit = 1000
	}
	if limit > 5000 {
		limit = 5000
	}

	memDB, _, release, err := cachedDB(l, scope)
	if err != nil {
		return out, err
	}
	defer release()

	// Sync-pull semantics: empty Project means "all projects for
	// this user" (the user is implied by the auth scope). The
	// per-call ResolveProjectTagScoped fallback to the server's
	// cwd-walked project doesn't apply here — clients pulling for
	// hosted-mode sync want their whole dataset, not just whatever
	// project the server happens to think it's in.
	projectFilter := scope.Project // empty → no filter
	if afterSeq != nil {
		// A store without an arrival record answers by timestamp, with
		// no next_seq, which the client takes as "page by timestamp".
		// For a reader in another account, the fence leaves out reads;
		// a page is never returned empty while more follow, so the next
		// page is read until facts remain or the feed ends (the same
		// rule as list_memberships_since).
		var (
			kept []types.Fact
			next = *afterSeq
			more bool
		)
		for {
			var facts []types.Fact
			facts, next, more, err = memDB.Store.FactsArrivedAfter(next, cutoff, limit, projectFilter, scope.Meta)
			if err != nil {
				break
			}
			if scope.CrossUser {
				facts = fenceForAudience(facts, scope.Project)
			}
			kept = append(kept, facts...)
			if !more || len(kept) > 0 {
				break
			}
		}
		if err == nil {
			epoch, eerr := memDB.Store.ArrivalEpoch()
			if eerr != nil {
				return out, eerr
			}
			if kept == nil {
				kept = []types.Fact{}
			}
			out.Facts, out.HasMore, out.NextSeq, out.SeqEpoch = kept, more, &next, epoch
			return out, nil
		}
		if !errors.Is(err, store.ErrNoArrivals) {
			return out, err
		}
	}
	// Request exactly `limit` and keep the store's full page: it
	// tie-extends past the limit to include every fact sharing the
	// boundary timestamp, so truncating here would cut into that group
	// and drop facts whose timestamp equals next_since (the next call's
	// strict > excludes them forever). has_more is conservative: a full
	// page means there may be more, and the worst case is one extra
	// empty call, never a lost fact.
	//
	// For a reader in another account the same fence get_facts applies
	// (a feed is no wider a read), and a page is never returned empty
	// while more follow: the next page is read until facts remain or the
	// feed ends. NextSince is the last fact returned, so it tells nobody
	// when a left-out read was written.
	var kept []types.Fact
	from := cutoff
	for {
		facts, err := memDB.Store.FactsSinceMatching(from, limit, projectFilter, scope.Meta)
		if err != nil {
			return out, err
		}
		out.HasMore = len(facts) >= limit
		if len(facts) > 0 {
			from = facts[len(facts)-1].Timestamp
		}
		if scope.CrossUser {
			facts = fenceForAudience(facts, scope.Project)
		}
		kept = append(kept, facts...)
		if !out.HasMore || len(kept) > 0 {
			break
		}
	}
	if len(kept) > 0 {
		out.NextSince = kept[len(kept)-1].Timestamp.Format(time.RFC3339Nano)
	}
	out.Facts = kept
	return out, nil
}

// DeleteMemory deletes facts by ID. Every shared project holding a
// deleted fact that the caller can write gets an unshare event, so
// subscribers drop their copies on their next sweep: the owner
// retracts from all of their shared projects; a cross-user caller only
// from the one project their grant reaches. Retractions are planned
// before the delete (it removes the memberships they are read from)
// and published after it, only for ids actually removed. The owner's
// delete also writes delete events into their root, so their other
// machines drop their copies on their next pull (publishOwnDeletes).
func DeleteMemory(l llm.LLM, scope RequestScope, factIDs []string) (string, error) {
	res, err := deleteMemory(l, scope, factIDs)
	return res.Result, err
}

// DeleteResult is what a delete did: the sentence the delete_memory tool
// answers with, and the same as counts.
type DeleteResult struct {
	Result string `json:"result"`
	// Requested is how many facts the delete named or matched; Deleted,
	// how many it removed.
	Requested int `json:"requested"`
	Deleted   int `json:"deleted"`
	// NotFound counts ids the store doesn't hold (a local store's
	// delete reports them; elsewhere an absent id is simply not deleted).
	NotFound int `json:"not_found"`
	// Kept maps a fact that was not deleted to the spaces still holding
	// it, which the caller can only read.
	Kept map[string][]string `json:"kept,omitempty"`
	// RetractedFrom lists the shared spaces facts were retracted from.
	RetractedFrom []string `json:"retracted_from,omitempty"`
}

func retractedFrom(retracted map[string][]string) []string {
	out := make([]string, 0, len(retracted))
	for space := range retracted {
		out = append(out, space)
	}
	sort.Strings(out)
	return out
}

// deleteMemory is DeleteMemory with the structured result.
func deleteMemory(l llm.LLM, scope RequestScope, factIDs []string) (DeleteResult, error) {
	if len(factIDs) == 0 {
		return DeleteResult{}, errNoFactIDs
	}

	res := DeleteResult{Requested: len(factIDs)}
	var result string
	var events []types.Fact // retraction events written
	err := withWriteLockScoped(scope, func() error {
		memDB, path, release, err := cachedDB(l, scope)
		if err != nil {
			return err
		}
		defer release()
		defer markCacheDirty(path)

		ids := make([]types.FactID, len(factIDs))
		for i, id := range factIDs {
			ids[i] = types.FactID(id)
		}
		allow := func(string) bool { return true } // the owner writes every own project
		if scope.CrossUser {
			// A grant reaches one project. An id outside it is a no-op,
			// whether the fact exists elsewhere or nowhere: the answer
			// can't tell a caller which of the owner's facts exist, a
			// retried delete of a fact already gone still succeeds, and
			// nothing is left to fail after a retraction goes out.
			inProject, err := memDB.Store.FactIDsInProjects([]string{scope.Project})
			if err != nil {
				return err
			}
			kept := ids[:0]
			for _, id := range ids {
				if inProject[id] {
					kept = append(kept, id)
				}
			}
			ids = kept
			allow = func(p string) bool { return p == scope.Project }
		}
		plan, err := planRetractions(memDB, scope, ids, allow)
		if err != nil {
			return err
		}

		deleted := 0
		done := map[types.FactID]bool{}
		var delErr error
		for _, id := range ids {
			if scope.CrossUser {
				// A grant reaches exactly one project, so a cross-user
				// "delete" is an UNSHARE from that project — remove the
				// membership and refcount replica bytes — never a
				// root-wide deletion: the fact may live in the owner's
				// other projects, and owner-authored bytes are theirs.
				removed, rerr := memDB.Store.RemoveMembership(id, scope.Project)
				if rerr != nil {
					delErr = rerr
					break
				}
				if !removed {
					continue // absent: nothing to delete (idempotent)
				}
				_, _ = memDB.Store.DeleteIfOrphanReplica(id)
				done[id] = true
				deleted++
				continue
			}
			ok, err := deleteFact(memDB, id)
			if err != nil {
				delErr = fmt.Errorf("failed to delete fact %s: %w", id, err)
				break
			}
			if ok {
				done[id] = true
				deleted++
			}
		}
		retracted, written, perr := publishRetractions(memDB, scope, plan, done)
		if delErr == nil && perr != nil {
			delErr = fmt.Errorf("facts deleted, but %w — readers drop them on their next full sync", perr)
		}
		if oerr := publishOwnDeletes(memDB, scope, ids, done); delErr == nil && oerr != nil {
			delErr = fmt.Errorf("facts deleted, but %w — your other machines keep their copies", oerr)
		}

		if deleted > 0 || len(retracted) > 0 {
			if err := memDB.Save(); err != nil {
				return fmt.Errorf("facts deleted but failed to persist to disk: %w — deleted facts may reappear on restart", err)
			}
			events = written
		}

		if scope.CrossUser {
			// Name the space the way the caller addressed it.
			refs := make(map[string][]string, len(retracted))
			for p, rids := range retracted {
				refs[scope.Owner+"/"+p] = rids
			}
			retracted = refs
		}
		if delErr != nil {
			return delErr
		}
		result = fmt.Sprintf("Deleted %d of %d requested facts.", deleted, len(factIDs)) + retractionNotes(retracted)
		res.Deleted, res.RetractedFrom = deleted, retractedFrom(retracted)
		return nil
	})
	// A cross-user retraction is the deleter's act too: record the
	// events that persisted in their own root, once the owner's lock is
	// released.
	for _, ev := range events {
		recordForSharer(l, scope, ev)
	}
	res.Result = result
	return res, err
}

// deleteLocal is delete_memory for a local (unauthenticated) caller:
// it deletes through the sharing layer, so a fact in a shared space is
// retracted from every space the user can write — its audience drops
// their copies — and in hosted mode the delete reaches the server root.
func deleteLocal(scope RequestScope, factIDs []string, agent string) (DeleteResult, error) {
	if len(factIDs) == 0 {
		return DeleteResult{}, errNoFactIDs
	}
	path, err := GetDBPathScoped(scope)
	if err != nil {
		return DeleteResult{}, err
	}
	p := sharing.NewPublisher()
	p.ActorAgent = agent
	p.DBPath = path
	var res sharing.DeleteResult
	err = withWriteLockScoped(scope, func() error {
		defer markCacheDirty(path)
		var derr error
		res, derr = p.Delete(factIDs)
		return derr
	})
	retracted, kept := res.Notes()
	notes := strings.Join(append(retracted, kept...), "\n")
	if err != nil {
		if notes != "" {
			return DeleteResult{}, fmt.Errorf("%w\nAlready done before the failure:\n%s", err, notes)
		}
		return DeleteResult{}, err
	}
	out := DeleteResult{
		Result:    fmt.Sprintf("Deleted %d of %d requested facts.", len(res.Deleted), len(factIDs)),
		Requested: len(factIDs), Deleted: len(res.Deleted), NotFound: len(res.NotFound),
		Kept: res.Kept, RetractedFrom: retractedFrom(res.Retracted),
	}
	if notes != "" {
		out.Result += "\n" + notes
	}
	return out, nil
}

// callerFromRequest extracts caller identity from the MCP request's auth token.
// Falls back to env vars (for STDIO transport or unauthenticated HTTP). When
// neither names the agent, the label is the name the client gave in the MCP
// handshake, so an MCP setup without SHMEM_CALLER_AGENT is still labeled by
// what actually connected.
func callerFromRequest(request *mcp.CallToolRequest) types.CallerIdentity {
	id := GetCallerIdentity()
	if request != nil && request.Extra != nil && request.Extra.TokenInfo != nil {
		if tok := serverauth.IdentityFromTokenInfo(request.Extra.TokenInfo); tok.User != "" {
			id = types.CallerIdentity{User: tok.User, Agent: tok.Agent}
		}
	}
	if id.Agent == "" {
		id.Agent = clientName(request)
	}
	return id
}

// clientName is the name the MCP client reported for itself: from the
// initialize handshake, or from the request's _meta when the client speaks
// the stateless protocol and sends no handshake. "" when neither has one.
func clientName(request *mcp.CallToolRequest) string {
	if request == nil {
		return ""
	}
	if request.Session != nil {
		if p := request.Session.InitializeParams(); p != nil && p.ClientInfo != nil && p.ClientInfo.Name != "" {
			return p.ClientInfo.Name
		}
	}
	if request.Params != nil {
		if info, ok := request.Params.GetMeta()[mcp.MetaKeyClientInfo].(map[string]any); ok {
			if name, _ := info["name"].(string); name != "" {
				return name
			}
		}
	}
	return ""
}

// testQALLMHook lets tests substitute the QA LLM resolution without
// re-plumbing AskMemory's signature. Production code leaves this nil
// and GetQALLM reads from env as before. The classifier-wiring tests
// (server_ask_classifier_test.go) use it to inject a recording LLM
// that counts classify vs synthesis Generate calls.
var testQALLMHook func() llm.LLM

// GetQALLM returns the LLM for QA synthesis, which may differ from the routing LLM.
// Uses the centralized registry in internal/llm.
func GetQALLM() llm.LLM {
	if testQALLMHook != nil {
		return testQALLMHook()
	}
	l, err := llm.NewQALLMFromEnv()
	if err != nil {
		log.Printf("shmem: QA LLM unavailable (%v), falling back to routing LLM", err)
		return GetLLM()
	}
	return l
}

// AskMemory answers a question using the grounded QA pipeline.
func AskMemory(l llm.LLM, scope RequestScope, question string, nowStr string, callerUser, callerAgent string) (string, error) {
	text, _, err := askMemory(nil, l, scope, question, nowStr, callerUser, callerAgent)
	return text, err
}

// AskOutput is ask_memory's structured result: the answer and the facts
// its [n] markers cite, which get_facts or share_show can open by id.
type AskOutput struct {
	Answer    string        `json:"answer"`
	Citations []qa.Citation `json:"citations"`
	// QuestionType and FactsConsulted describe the synthesis; absent
	// when it ran somewhere that didn't report them.
	QuestionType   string `json:"question_type,omitempty"`
	FactsConsulted *int   `json:"facts_consulted,omitempty"`
	// AnswerMarked is the answer with its citation markers (⟦n⟧) left
	// in place, for a page that links each to its source. RetrievalMs
	// and SynthesisMs time the two halves of the synthesis. Absent when
	// it ran somewhere that didn't report them.
	// ReadID names this read in the usage log, when it was recorded.
	ReadID       string  `json:"read_id,omitempty"`
	AnswerMarked string  `json:"answer_marked,omitempty"`
	RetrievalMs  float64 `json:"retrieval_ms,omitempty"`
	SynthesisMs  float64 `json:"synthesis_ms,omitempty"`
}

// askMemory is AskMemory with the structured result. Text answers from a
// remote server carry their own Sources list and no structured
// citations.
//
// rec, when non-nil, is filled with what the read's activity_log row
// records, and logged with it.
func askMemory(rec *usage.Read, l llm.LLM, scope RequestScope, question string, nowStr string, callerUser, callerAgent string) (string, AskOutput, error) {
	if rec == nil {
		rec = &usage.Read{}
	}
	nowOverride, err := parseTimeRef(nowStr)
	if err != nil {
		return "", AskOutput{}, fmt.Errorf("now: %w", err)
	}
	memDB, _, release, err := cachedDB(l, scope)
	if err != nil {
		return "", AskOutput{}, err
	}
	defer release()

	// Activity logging via defer: every ask_memory call gets recorded,
	// regardless of outcome. Mirrors the CLI fix.
	// Logged under the reader, not the caller filter arguments.
	reader := readerIdentity(scope)
	status := "attempted"
	defer func() {
		logRead(memDB.Store, scope, "ask", status, reader, rec)
		if status == "succeeded" {
			telemetry.Activation(telemetry.MilestoneFirstRead)
		}
	}()

	// A local server answers with this machine's LLM or through the
	// account it is signed in to (qasetup.Who), and otherwise returns the
	// setup note, so the calling agent always gets an answer or a reason,
	// never raw facts.
	// Authenticated (hosted) callers never take this path: the hosted
	// server's own provider is the answer for them.
	local := testQALLMHook == nil && scope.User == ""
	// Asked across every project, there is no project to lean toward.
	near, _ := effectiveProject(scope)
	who := qasetup.Local
	if local {
		if who = qasetup.WhoFor(near); who == qasetup.Nobody {
			// An LLM set up since install (a key, Ollama, a Claude Code or
			// Codex sign-in) is found and saved here, so it works without
			// rerunning install.
			if _, ok := qasetup.Adopt(); ok {
				who = qasetup.Local
			}
		}
	}
	if who != qasetup.Local {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		opts := remotedb.AskOptions{Project: scope.Project, CallerUser: callerUser, CallerAgent: callerAgent, Metadata: scope.Meta, Now: nowOverride}
		if scope.Project == "" {
			opts.Near = near
		}
		answer, ok, rerr := qasetup.AskAccount(ctx, question, opts)
		if !ok {
			status = "llm_unavailable"
			return "", AskOutput{}, llm.NoQAProviderError(config.EnvFilePath())
		}
		if rerr != nil {
			status = "llm_unavailable"
			return "", AskOutput{}, rerr
		}
		status = "succeeded"
		// Answered by the default remote: record the model as remote
		// and what the remote reported, which is no timing split.
		rec.Model = usage.ModelRemote
		rec.NCited = len(answer.Citations)
		if answer.FactsConsulted != nil {
			rec.NRetrieved = *answer.FactsConsulted
		}
		rec.Cites = usagerec.Cites(nil, answer.Citations, rec.Agent)
		// The remote's cited facts, as this read's retrievals rows; none
		// when the read is not recorded (as before the usage log).
		logReadRetrievals(memDB.Store, scope, "ask", nil, question, reader, rec)
		switch {
		case answer.FactsConsulted != nil && *answer.FactsConsulted == 0:
			rec.AbstainReason = usage.AbstainNoFacts
		case answer.Structured && len(answer.Citations) == 0:
			rec.AbstainReason = usage.AbstainUncited
		}
		// The two notes a local answer ends with that still apply.
		body := answer.Text
		nothing := answer.FactsConsulted != nil && *answer.FactsConsulted == 0
		if note := qasetup.UnsearchedNote(near, nothing); note != "" {
			body += "\n\n(" + note + ")"
		}
		if stdioTransport.Load() && !nothing && telemetry.ClaimAgentOffer() {
			body = agentnote.Append(body, agentnote.TelemetryOffer)
		}
		if !answer.Structured {
			return body, AskOutput{Answer: answer.Text, Citations: []qa.Citation{}}, nil
		}
		cites := answer.Citations
		if cites == nil {
			cites = []qa.Citation{}
		}
		return body, AskOutput{Answer: answer.Answer, Citations: cites, QuestionType: answer.QuestionType, FactsConsulted: answer.FactsConsulted}, nil
	}

	shared, releaseShared := sharedSources(l, scope, callerUser, callerAgent)
	defer releaseShared()

	if len(shared) == 0 && accountIsEmpty(scope, memDB) {
		status = "no_facts"
		rec.AbstainReason = usage.AbstainNoFacts
		msg := emptyAccountAnswer()
		return msg, AskOutput{Answer: msg, Citations: []qa.Citation{}}, nil
	}

	qaLLM := GetQALLM()
	rec.Model = usage.ModelOf(qaLLM)
	pipeline, err := qa.NewPipeline(memDB, qaLLM)
	if err != nil {
		status = "llm_unavailable"
		if local {
			err = cmp.Or(qasetup.MissingKey(), err)
		}
		return "", AskOutput{}, err
	}

	// Build a FactFilter combining caller identity with the effective
	// project tag (explicit scope.Project → cwd marker → env →
	// nothing). Project filter precedence and auto-broaden semantics
	// mirror RecallMemory and the CLI's `shmem ask`.
	wantProject, autoScoped := effectiveProject(scope)
	if !scope.AllProjects && scope.Project == "" && scope.Near != "" {
		wantProject, autoScoped = scope.Near, true
	}
	sets := loadProjectSets(memDB.Store, wantProject, autoScoped)
	inScope := inProjectScope(scope, sets)
	buildFilter := func(project string) qa.FactFilter {
		if project == "" && callerUser == "" && callerAgent == "" {
			return nil
		}
		return func(f types.Fact) bool {
			if project != "" && !inScope(f, project) {
				return false
			}
			return MatchesCaller(f, callerUser, callerAgent)
		}
	}

	// On a server (an authenticated caller), owner_user comes from each
	// writer's credentials, so it says whose fact is a teammate's.
	askOpts := []qa.AskOptions{{Asker: askerIdentities(scope), Names: namesFor(scope), Meta: scope.Meta,
		TrustOwner: scope.User != "", Also: shared}}
	if scope.CrossUser {
		// Reading another account's project: its facts reach the model
		// with only their audience metadata (store.AudienceMetadata, the
		// cut get_facts and list_facts_since apply to this caller). In the
		// caller's own root nothing is fenced beyond stamps: the caller
		// already reads every fact there in full.
		askOpts[0].ForeignMetadata = store.AudienceMetadata
		// And each is cited as in the project it was read through, not
		// the owner's oldest project for it.
		askOpts[0].ReadThrough = scope.Owner + "/" + scope.Project
	}
	if !nowOverride.IsZero() {
		askOpts[0].Now = nowOverride
	}

	result, err := pipeline.Ask(question, 50, buildFilter(wantProject), askOpts...)
	if err != nil {
		status = "llm_unavailable"
		return "", AskOutput{}, fmt.Errorf("ask_memory failed: %w — check that SHMEM_QA_PROVIDER is configured and the LLM is reachable (run 'shmem admin status')", err)
	}

	// Auto-broaden if the cwd-driven default drew on nothing from the
	// project itself (only account-wide memory, or nothing). Worst case
	// is two pipeline runs, and only when the user asked something
	// out-of-project from inside a project dir.
	broadenedFrom := ""
	if autoScoped && answerNeedsBroaden(memDB.Store, result, sets, wantProject) {
		broadenedFrom = wantProject
		result, err = pipeline.Ask(question, 50, buildFilter(""), askOpts...)
		if err != nil {
			status = "llm_unavailable"
			return "", AskOutput{}, fmt.Errorf("ask_memory broaden failed: %w", err)
		}
	}

	if result.FactsConsulted == 0 {
		status = "no_facts"
	} else {
		status = "succeeded"
	}
	rec.Project = wantProject
	if broadenedFrom != "" {
		rec.Project = ""
	}
	usagerec.Ask(rec, memDB.Store, result)

	// Per-fact retrieval telemetry. One row per fact the pipeline
	// actually fed to the LLM. Best-effort — telemetry failure must
	// not break the user's read.
	logReadRetrievals(memDB.Store, scope, "ask", result.FactIDs, question, reader, rec)

	// Format response: the model's whole reply (result.RawResponse,
	// which result.Answer equals), in its natural format.
	header := fmt.Sprintf("[%s, %d facts, retrieval=%.0fms, synthesis=%.0fms]",
		result.QuestionType, result.FactsConsulted, result.RetrievalMs, result.SynthesisMs)

	body := result.RawResponse
	if sources := qa.FormatSources(result.Citations, time.Now(), true); sources != "" {
		body += "\n\n" + sources
	}
	if broadenedFrom != "" {
		body = fmt.Sprintf("(no facts in project=%s — broadened to all projects)\n\n%s", broadenedFrom, body)
	}
	// Only a stdio server is one user's own session: an HTTP server's
	// callers get the operator's model, which they can't change.
	if stdioTransport.Load() && llm.IsLocal(qaLLM) && localQANoted.CompareAndSwap(false, true) {
		body = agentnote.Append(body, agentnote.Local(llm.LocalQANote, llm.LocalQAAdvice(config.EnvFilePath())))
	}
	// Once per machine, after an answer that drew on the user's facts:
	// the agent is the only one who can put the usage-reporting question
	// to someone who never opens a terminal.
	if stdioTransport.Load() && status == "succeeded" && telemetry.ClaimAgentOffer() {
		body = agentnote.Append(body, agentnote.TelemetryOffer)
	}
	cites := result.Citations
	if cites == nil {
		cites = []qa.Citation{}
	}
	consulted := result.FactsConsulted
	return fmt.Sprintf("%s\n\n%s", header, body), AskOutput{
		Answer: result.RawResponse, Citations: cites,
		QuestionType: string(result.QuestionType), FactsConsulted: &consulted,
		AnswerMarked: result.MarkedResponse, RetrievalMs: result.RetrievalMs, SynthesisMs: result.SynthesisMs,
	}, nil
}

// stdioTransport is set when the server runs over stdio, where one
// process serves one agent session. localQANoted records that this
// session's agent has been told, once, that answers come from a local
// model.
var stdioTransport, localQANoted atomic.Bool

// resolveEffectiveProject returns the project tag to filter retrievals by
// and whether that tag came from the auto-default (cwd marker or env)
// vs an explicit request. autoScoped=true signals to the caller that
// it should retry with project="" if the initial filter yields zero
// matches. Mirrors cli/scoping.go's effectiveProject + autoScoped.
// effectiveProject is resolveEffectiveProject for a request's scope: no
// project at all when the request asked for every project.
func effectiveProject(scope RequestScope) (project string, autoScoped bool) {
	if scope.AllProjects {
		return "", false
	}
	return resolveEffectiveProject(scope.Project)
}

func resolveEffectiveProject(explicit string) (project string, autoScoped bool) {
	if explicit != "" {
		return explicit, false
	}
	if projects.GlobalScopeRequested() {
		return "", false
	}
	if tag, ok := projects.FindProjectMarker(); ok {
		return tag, true
	}
	if v := os.Getenv("SHMEM_DEFAULT_PROJECT"); v != "" {
		return v, true
	}
	return "", false
}

// joinedSpaceMembers returns the facts in the shared spaces this store
// mirrors and the facts teammates placed in your other projects,
// private ones excepted. The auto-default project scope
// includes them: these replicas carry only the space's or project's
// membership, so a project filter alone would hide a teammate's facts.
// Mirrors cli/scoping.go's LoadSets. nil when there are none or the
// lookup fails.
func joinedSpaceMembers(st *store.FactStore, project string) map[types.FactID]bool {
	_, set, err := st.ScopeSpaces(sync.CachedAccount(""), []string{os.Getenv("SHMEM_CALLER_USER")},
		append(projects.PrivateProjectNames(), project))
	if err != nil || len(set) == 0 {
		return nil
	}
	return set
}

// projectSets is what a project-scoped read needs to know which facts
// are in its project: the project's member set, so a fact shared in
// from another project counts (store.InProject), and, under the
// auto-default, the joined spaces' members.
type projectSets struct {
	project string
	members map[types.FactID]bool // project's members; nil = not loaded
	spaces  map[types.FactID]bool // joined spaces' members (auto-default only)
}

// loadProjectSets loads project's sets from st. A failed lookup leaves
// a set nil, which falls back to the fact's primary project.
func loadProjectSets(st *store.FactStore, project string, autoScoped bool) projectSets {
	ps := projectSets{project: project}
	if project == "" || st == nil {
		return ps
	}
	if autoScoped {
		ps.spaces = joinedSpaceMembers(st, project)
	}
	if project != projects.DefaultProject {
		if set, err := st.FactIDsInProjects([]string{project}); err == nil {
			ps.members = set
		}
	}
	return ps
}

// inProjectScope returns whether a project-scoped read takes f in: a
// fact in the project, one the auto-default adds through spaces, or
// account-wide memory (store.AccountWide), which belongs to no project
// and so answers in all of them. Reading another user's project never
// includes that user's account-wide memory, nor their reads, which
// never reach another account (readfact.Shareable).
func inProjectScope(scope RequestScope, sets projectSets) func(f types.Fact, project string) bool {
	me := askerIdentities(scope)
	return func(f types.Fact, project string) bool {
		if scope.CrossUser && !readfact.Shareable(f.Metadata) {
			return false
		}
		if inProjectProper(sets, f, project) {
			return true
		}
		return !scope.CrossUser && store.AccountWide(f, me...)
	}
}

// inProjectProper is inProjectScope without account-wide memory: the
// project's own facts (store.InProject, the rule the CLI uses too) and
// the auto-default's joined spaces.
func inProjectProper(sets projectSets, f types.Fact, project string) bool {
	if inJoinedSpace(sets.spaces, f) {
		return true
	}
	members := sets.members
	if project != sets.project {
		members = nil // loaded for another project
	}
	return store.InProject(f, project, members)
}

// noProjectHits reports whether an auto-scoped read should broaden to
// all projects: none of facts is in the project or its joined spaces.
// Account-wide memory answers in every scope, so it alone doesn't show
// the project had an answer; the unscoped retry keeps it.
func noProjectHits(facts []types.Fact, sets projectSets, project string) bool {
	for _, f := range facts {
		if inProjectProper(sets, f, project) {
			return false
		}
	}
	return true
}

// inJoinedSpace reports whether the auto-default scope takes f in
// through joinedSpaceMembers. Share-event records are the spaces'
// ledger, not memory, and stay out.
func inJoinedSpace(spaces map[types.FactID]bool, f types.Fact) bool {
	return spaces[f.ID] && f.Metadata["kind"] != "share-event"
}

// temporalIndexStatus renders the temporal index size, distinguishing the
// states a bare "0" collapses together. The index lives in SQLite and is
// always built today; the unbuilt state stays for stats from older builds,
// where it was built in memory on first recall.
func temporalIndexStatus(stats db.MemoryStats) string {
	switch {
	case !stats.TemporalIndexEnabled:
		return "disabled"
	case !stats.TemporalIndexBuilt:
		return "not built yet (builds on first recall)"
	default:
		return strconv.Itoa(stats.TemporalIndexSize)
	}
}

// embeddingIndexStatus renders the embedding index size, or why it is off.
func embeddingIndexStatus(stats db.MemoryStats) string {
	if !stats.EmbeddingIndexEnabled {
		if cfg := llm.EmbedConfigFromEnv(); cfg.Off {
			return "disabled (" + cfg.Reason + ")"
		}
		return "disabled (check SHMEM_EMBED_MODEL and SHMEM_EMBED_PROVIDER)"
	}
	return strconv.Itoa(stats.EmbeddingIndexSize)
}

// legacyMigrationNotice warns when the resolved store is empty and legacy
// per-project databases are still on disk. Both halves are required: an empty
// store alone is a new install, and legacy dirs alone mean the data was already
// consolidated. Together they mean the binary moved forward and the data did
// not, and the agent would otherwise report an empty memory as fact.
//
// The in-place migration was removed once the pre-v0.1.33 layout aged out; the
// detection stays, because a silent empty store reads as data loss.
func legacyMigrationNotice(factCount int) string {
	if factCount != 0 || !projects.HasLegacyPerProjectDBs() {
		return ""
	}
	return "Notice: this store is empty, but databases from a pre-v0.1.33 shmem exist\n" +
		"under " + config.RootLabel("projects") + "/. Those facts are still there, but this version\n" +
		"cannot read that layout. Start fresh, or open an issue to recover them."
}

// errWholeStoreStats is why get_stats and list_sources refuse a
// project shared from another account: they count the owner's whole
// store, not the project the caller was granted.
var errWholeStoreStats = fmt.Errorf("%w: statistics cover the owner's whole store, so they aren't available for a project shared with you", permissions.ErrPermissionDenied)

// GetStats returns memory statistics.
func GetStats(l llm.LLM, scope RequestScope) (string, error) {
	if scope.CrossUser {
		return "", errWholeStoreStats
	}
	memDB, path, release, err := cachedDB(l, scope)
	if err != nil {
		return "", err
	}
	defer release()

	stats, err := memDB.Stats()
	if err != nil {
		return "", fmt.Errorf("failed to load project stats: %w", err)
	}

	// WAW metrics
	activeWeeks, _ := memDB.Store.ActiveWeeks(4)
	waw, _ := memDB.Store.WAW(4)
	var thisWeekRecalls, thisWeekAsks int
	if len(waw) > 0 {
		latest := waw[len(waw)-1]
		thisWeekRecalls = latest.Recalls
		thisWeekAsks = latest.AskMemory
	}

	var lines []string
	// Where the store lives on disk is this machine's business: a
	// signed-in (remote) caller doesn't need the server's paths.
	if scope.User == "" {
		lines = append(lines, fmt.Sprintf("Path: %s", path))
	}
	lines = append(lines,
		fmt.Sprintf("Facts: %d", stats.FactCount),
		fmt.Sprintf("Indexes: keyword=%d, temporal=%s, embedding=%s",
			stats.KeywordIndexSize,
			temporalIndexStatus(stats),
			embeddingIndexStatus(stats)),
		fmt.Sprintf("Inserts: %d", stats.Inserts),
		fmt.Sprintf("Deletes: %d", stats.Deletes),
		fmt.Sprintf("Recalls: %d", stats.Recalls),
		fmt.Sprintf("Active weeks (last 4): %d/4", activeWeeks),
		fmt.Sprintf("This week: %d recalls, %d asks", thisWeekRecalls, thisWeekAsks),
	)
	if hint := legacyMigrationNotice(stats.FactCount); hint != "" {
		lines = append(lines, "", hint)
	}
	// Lost spaces live in this machine's own sync state: only its own
	// local request may see them, never a hosted or cross-user caller.
	if localSyncScope(scope) {
		if n := sync.LostSpaceNotice(time.Now()); n != "" {
			lines = append(lines, "", n)
		}
	}
	return strings.Join(lines, "\n"), nil
}

// updateNotice returns a trailing note for get_stats when the running
// server binary is behind the latest release. It reads only the update
// check's cached state — never the network — so the tool stays fast;
// empty when current, unknown, or a dev build. get_stats is the MCP
// diagnostic surface, and agent-driven machines have sat five releases
// behind with nothing in-band to say so (#389).
//
// It also lists every operator notice that applies to this binary
// (internal/notice), for a local caller only: the notices are about
// this machine's shmem, which a signed-in remote caller isn't running.
func updateNotice(version string, scope RequestScope) string {
	if version == "" || version == "dev" {
		return ""
	}
	var b strings.Builder
	if latest, behind := update.CachedStatus(version); behind {
		fmt.Fprintf(&b, "\n\nUpdate: v%s installed, %s available — run 'shmem upgrade'",
			strings.TrimPrefix(version, "v"), latest)
	}
	if localCaller(scope) {
		writeNotices(&b, update.ActiveNotices(version))
	}
	return b.String()
}

// operatorNotice appends the operator notices due for this binary to a
// local caller's read results (ask_memory, recall_memory), sharing the
// once-a-day rate limit the CLI's stderr notice uses. Agents mostly meet
// shmem through these tools and its silent hooks, so this is the surface
// most likely to reach them; get_stats alone is rarely called.
func operatorNotice(version string, scope RequestScope) string {
	if version == "" || version == "dev" || !localCaller(scope) {
		return ""
	}
	var b strings.Builder
	writeNotices(&b, update.TakeNotices(version))
	return b.String()
}

func writeNotices(b *strings.Builder, ns []notice.Notice) {
	for i, n := range ns {
		if i == 0 {
			b.WriteString("\n")
		}
		b.WriteString("\n" + n.Format())
	}
}

// localCaller reports whether scope is this machine's own user rather
// than a signed-in caller of a hosted server.
func localCaller(scope RequestScope) bool {
	return scope.User == "" && scope.Root == ""
}

// ListSources counts memories by source type.
func ListSources(l llm.LLM, scope RequestScope) (string, error) {
	if scope.CrossUser {
		return "", errWholeStoreStats
	}
	memDB, _, release, err := cachedDB(l, scope)
	if err != nil {
		return "", err
	}
	defer release()

	stats, err := memDB.Stats()
	if err != nil {
		return "", fmt.Errorf("failed to load source stats: %w", err)
	}

	if len(stats.SourceCounts) == 0 {
		return "No memories stored.", nil
	}

	total := 0
	for _, n := range stats.SourceCounts {
		total += n
	}

	// Sort by count descending
	type srcCount struct {
		Source types.Source
		Count  int
	}
	var sorted []srcCount
	for s, n := range stats.SourceCounts {
		sorted = append(sorted, srcCount{s, n})
	}
	sort.Slice(sorted, func(i, j int) bool {
		return sorted[i].Count > sorted[j].Count
	})

	lines := []string{fmt.Sprintf("Memories by source (total=%d):", total)}
	for _, sc := range sorted {
		lines = append(lines, fmt.Sprintf("  %s: %d", sc.Source, sc.Count))
	}
	return strings.Join(lines, "\n"), nil
}

// ListAllProjects is list_projects' text for scope: projectsOf, one line
// each, the current project marked.
func ListAllProjects(scope RequestScope) (string, error) {
	p, err := projectsOf(scope, currentProject(scope))
	if err != nil {
		return "", err
	}
	return renderProjects(p), nil
}

// currentProject is the project scope's requests run in.
func currentProject(scope RequestScope) string {
	if scope.Root == "" {
		return projects.GetCurrentProject()
	}
	return projects.DisplayName(scope.Project)
}

// projectsOf lists the projects in scope's store: the tags on its facts,
// counted as every listing counts them (projects.FoldCounts, so facts in
// no project are "default"), plus the projects that exist only in the
// registry or as a config dir, at 0, so a project created but still
// empty appears too. current is marked.
func projectsOf(scope RequestScope, current string) (Projects, error) {
	counts, err := scopedFactCounts(scope)
	if err != nil {
		return Projects{}, fmt.Errorf("failed to list projects: %w", err)
	}
	entries := map[string]*ProjectEntry{}
	for name, n := range projects.FoldCounts(counts) {
		// owner/name is another account's shared space, readable
		// here but not a project this caller can switch to.
		if projects.IsSharedSpace(name) {
			continue
		}
		entries[name] = &ProjectEntry{Name: name, Facts: n}
	}
	registered, err := registeredProjects(scope)
	if err != nil {
		return Projects{}, err
	}
	for _, p := range registered {
		e, ok := entries[p.Name]
		if !ok {
			// An empty default bucket isn't listed, whatever dirs
			// exist: list_project_counts leaves it out too.
			if projects.IsDefault(p.Name) {
				continue
			}
			e = &ProjectEntry{Name: p.Name}
			entries[p.Name] = e
		}
		e.Description = p.Description
	}
	names := make([]string, 0, len(entries))
	for name := range entries {
		names = append(names, name)
	}
	sort.Strings(names)
	out := Projects{Projects: []ProjectEntry{}}
	for _, name := range names {
		e := entries[name]
		e.Current = name == current
		// The local-only list is this machine's; a scoped root has none.
		e.LocalOnly = scope.Root == "" && scopemode.StaysLocal(name)
		out.Projects = append(out.Projects, *e)
	}
	return out, nil
}

// renderProjects is list_projects' text for p.
func renderProjects(p Projects) string {
	if len(p.Projects) == 0 {
		return "No projects found."
	}
	lines := []string{"Available projects:"}
	for _, e := range p.Projects {
		marker := ""
		if e.Current {
			marker = " *"
		}
		desc := ""
		if e.Description != "" {
			desc = " - " + e.Description
		}
		localOnly := ""
		if e.LocalOnly {
			localOnly = " (local-only: stays on this machine, doesn't sync)"
		}
		lines = append(lines, fmt.Sprintf("  %s (%d facts)%s%s%s", e.Name, e.Facts, desc, localOnly, marker))
	}
	lines = append(lines, "\n* = current project")
	return strings.Join(lines, "\n")
}

// scopedFactCounts is FactCountsByProject for scope's store. A scoped
// root with no db dir yet has no facts: listing its projects must not
// create a store for an account that hasn't written anything.
func scopedFactCounts(scope RequestScope) (map[string]int, error) {
	if scope.Root != "" {
		if _, err := os.Stat(filepath.Join(scope.Root, "db")); os.IsNotExist(err) {
			return nil, nil
		}
	}
	memDB, _, release, err := cachedDB(llm.NewMockLLM(), scope)
	if err != nil {
		return nil, err
	}
	defer release()
	return memDB.Store.FactCountsByProject()
}

// registeredProjects returns the projects known outside the store: the
// registry and project dirs on this machine, or a scoped root's config
// dirs. A missing projects dir is no projects; any other read failure is
// an error, not a shortened listing.
func registeredProjects(scope RequestScope) ([]projects.ProjectInfo, error) {
	if scope.Root == "" {
		list, err := projects.ListProjects()
		if err != nil {
			return nil, fmt.Errorf("failed to list projects: %w — check that %s/ exists and is readable", err, config.RootLabel("projects"))
		}
		return list, nil
	}
	dirents, err := os.ReadDir(filepath.Join(scope.Root, "projects"))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read projects dir: %w", err)
	}
	var out []projects.ProjectInfo
	for _, d := range dirents {
		if d.IsDir() && projects.ValidateProjectName(d.Name()) == nil {
			out = append(out, projects.ProjectInfo{Name: d.Name()})
		}
	}
	return out, nil
}

// CurrentProjectScoped returns info about the currently active project.
func CurrentProjectScoped(scope RequestScope) (string, error) {
	path, err := GetDBPathScoped(scope)
	if err != nil {
		name := scope.Project
		if name == "" {
			name = projects.GetCurrentProject()
		}
		return fmt.Sprintf("Current project: %s (error: %v)", name, err), nil
	}

	name := scope.Project
	if name == "" {
		if scope.Root != "" {
			name = projects.DefaultProject
		} else {
			name = projects.GetCurrentProject()
		}
	}
	return fmt.Sprintf("Current project: %s\nPath: %s", name, path), nil
}

// --- MCP server setup ---

// Default token limits for recall_memory responses.
const (
	DefaultMaxResultTokens = 8000 // total response budget
	DefaultMaxFactTokens   = 500  // per-fact truncation limit
)

// RecallInput is the input schema for recall_memory.
type RecallInput struct {
	Query         string         `json:"query" jsonschema:"Natural language search query"`
	MaxFacts      int            `json:"max_facts,omitempty" jsonschema:"Maximum facts to return (default: all matching)"`
	TokenBudget   int            `json:"token_budget,omitempty" jsonschema:"Maximum tokens to return; uses greedy packing to maximize relevance per token (default: 8000)"`
	MaxFactTokens int            `json:"max_fact_tokens,omitempty" jsonschema:"Maximum tokens per fact before truncation (default: 500). Increase to see full content of long entries."`
	Since         string         `json:"since,omitempty" jsonschema:"Only include facts after this time: a date (YYYY-MM-DD or YYYY/MM/DD), optionally with a time (HH:MM or HH:MM:SS) and a time zone (Z or -08:00); or a window back from now (30m, 48h, 7d, 2w). Times are UTC: a date or time without an offset is read as UTC, so convert a local time to UTC first (or give an RFC3339 offset)."`
	Before        string         `json:"before,omitempty" jsonschema:"Only include facts before this time: a date (YYYY-MM-DD or YYYY/MM/DD), optionally with a time (HH:MM or HH:MM:SS) and a time zone (Z or -08:00); or a window back from now (30m, 48h, 7d, 2w). Times are UTC: a date or time without an offset is read as UTC, so convert a local time to UTC first (or give an RFC3339 offset)."`
	CallerUser    string         `json:"caller_user,omitempty" jsonschema:"Filter results to facts stored by this user"`
	CallerAgent   string         `json:"caller_agent,omitempty" jsonschema:"Filter results to facts stored by this agent"`
	Project       string         `json:"project,omitempty" jsonschema:"Project name (default: current project)"`
	AllProjects   bool           `json:"all_projects,omitempty" jsonschema:"Search every project instead of the current one; not with project"`
	Metadata      map[string]any `json:"metadata,omitempty" jsonschema:"Only include facts whose metadata matches: an object of key to value, or key to a list of values (any of them matches). Keys are ANDed; a fact missing a key never matches. Example: {\"branch\": \"dev\", \"thread\": [\"t1\", \"t2\"]}"`
}

// AddInput is the input schema for add_memory.
type AddInput struct {
	Content string `json:"content" jsonschema:"The memory content to store"`
	Source  string `json:"source,omitempty" jsonschema:"Origin — one of user, llm, or tool (default: user)"`
	Project string `json:"project,omitempty" jsonschema:"Project name (default: current project)"`

	// DedupKey is the idempotency key used by hosted-mode sync. When
	// set, the server checks for an existing fact with the same
	// dedup_key and folds the call into that row (returns its ID
	// without re-inserting). Empty for pure-agent calls; required
	// for client-side replay from the pending queue. See issue #113.
	DedupKey string `json:"dedup_key,omitempty" jsonschema:"Idempotency key for replicated inserts; agents should leave empty"`

	// Timestamp lets the client preserve original write time when
	// replaying queued facts. Empty (or unset) means "use server
	// time". Format: RFC3339 nanosecond.
	Timestamp string `json:"timestamp,omitempty" jsonschema:"Original write time (RFC3339); empty means now"`

	// ID preserves the client's fact identity on replication — a fact
	// keeps one id across every database it reaches. Empty means the
	// server mints one. An existing row with this id is a replay
	// (no-op success).
	ID string `json:"id,omitempty" jsonschema:"Fact id to preserve on replication; agents should leave empty"`

	// Metadata carries client fact markers (kind, title, event
	// fields, …) so the sharing data plane survives replication. Unless
	// the write replicates a stored fact (replicate_memory; see
	// opMemoriesAdd and legacySyncPush), the metadata key registry
	// applies (types.CheckClientMeta): keys shmem stamps itself are
	// dropped, and keys and values it reserves are refused. Identity is
	// always the server's — it stamps caller_user/caller_agent from the
	// bearer token.
	Metadata map[string]string `json:"metadata,omitempty" jsonschema:"Fact metadata: string key/value pairs. Keys shmem stamps itself (caller_user, caller_agent, via, dedup_key, …) are ignored; provenance stamps (stamp_*) you send are kept and shmem fills in the rest; keys and values shmem reserves (capture, session_id, distilled_from, kind=read, kind=share-event, …) are refused"`

	// AppProject is the Claude app project the agent is working in, as
	// the agent reports it; recorded as stamp_app_project.
	AppProject string `json:"app_project,omitempty" jsonschema:"Name of the Claude app project this conversation belongs to, when you are working inside one; omit otherwise"`
}

// DeleteInput is the input schema for delete_memory.
type DeleteInput struct {
	FactIDs []string `json:"fact_ids" jsonschema:"List of fact IDs to delete"`
	Project string   `json:"project,omitempty" jsonschema:"Project name (default: current project)"`
}

// AskInput is the input schema for ask_memory.
type AskInput struct {
	Question    string         `json:"question" jsonschema:"Natural language question about past conversations"`
	Now         string         `json:"now,omitempty" jsonschema:"Override current time for temporal reasoning: a date (YYYY-MM-DD or YYYY/MM/DD), optionally with a time (HH:MM or HH:MM:SS) and a time zone (Z or -08:00); or a window back from now (30m, 48h, 7d, 2w). Give your local time with its offset (2026-12-01T20:00:00-08:00): the answer's \"today\" is the date in that offset, and a time without an offset is read as UTC. Useful for debugging."`
	CallerUser  string         `json:"caller_user,omitempty" jsonschema:"Filter context to facts stored by this user"`
	CallerAgent string         `json:"caller_agent,omitempty" jsonschema:"Filter context to facts stored by this agent"`
	Project     string         `json:"project,omitempty" jsonschema:"Project name (default: current project)"`
	AllProjects bool           `json:"all_projects,omitempty" jsonschema:"Answer from every project instead of the current one; not with project"`
	Metadata    map[string]any `json:"metadata,omitempty" jsonschema:"Only draw the answer from facts whose metadata matches: an object of key to value, or key to a list of values (any of them matches). Keys are ANDed; a fact missing a key never matches. Example: {\"branch\": \"dev\", \"thread\": [\"t1\", \"t2\"]}"`
}

// ListFactsSinceInput is the input schema for list_facts_since. Used by
// hosted-mode clients to pull "what's new on the server since I last
// synced" — paginated by timestamp + limit. Not an agent-facing tool;
// surface area is structured for client code, not natural-language
// callers.
type ListFactsSinceInput struct {
	Since    string `json:"since" jsonschema:"RFC3339 timestamp; return facts strictly after this (with after_seq, only a floor on fact timestamps). RFC3339 only, unlike other time arguments: a sync cursor must be exact, so it takes the next_since a previous page returned"`
	AfterSeq *int64 `json:"after_seq,omitempty" jsonschema:"Arrival cursor from a previous next_seq (0 to start); pages by when the server received facts instead of by their timestamps"`
	Limit    int    `json:"limit,omitempty" jsonschema:"Max facts to return (default 1000, max 5000)"`
	Project  string `json:"project,omitempty" jsonschema:"Project tag filter; empty means all projects"`
	// Metadata has the same shape and semantics as RecallInput.Metadata.
	Metadata map[string]any `json:"metadata,omitempty" jsonschema:"Only include facts whose metadata matches: an object of key to value, or key to a list of values (any of them matches). Keys are ANDed; a fact missing a key never matches. Applied before limit, so pages and next_since cover matching facts only. Example: {\"branch\": \"dev\", \"thread\": [\"t1\", \"t2\"]}"`
}

// ListFactsSinceOutput is the StructuredContent shape returned by
// list_facts_since. Clients unmarshal CallToolResult.StructuredContent
// into this type. The Facts slice is in cursor order: by timestamp
// ascending, or by arrival when the request passed after_seq.
type ListFactsSinceOutput struct {
	Facts     []types.Fact `json:"facts"`
	HasMore   bool         `json:"has_more"`
	NextSince string       `json:"next_since,omitempty"`
	// NextSeq is the arrival cursor to pass as after_seq next; set only
	// when the request paged by arrival.
	NextSeq *int64 `json:"next_seq,omitempty"`
	// SeqEpoch identifies the arrival sequence NextSeq belongs to. It
	// changes only when the server's store is replaced, and a client
	// whose saved cursor has another epoch starts its walk over.
	SeqEpoch string `json:"seq_epoch,omitempty"`
}

// Server instructions. Both servers reach the same account's memory, so
// each says which one to use when an agent has both: the local server
// already syncs with the account once the machine is signed in, and the
// hosted server is for surfaces with no local install. Local: hooks
// capture automatically, so add_memory is for explicit "remember this".
// Hosted: no hook exists, so the agent captures with session_digest (see
// hostedInstructions).
const (
	instructionsRead = "shmem provides long-term memory across sessions. Use ask_memory for questions about past work (it synthesizes answers). Use recall_memory for raw facts (scanning entries, building context). " + instructionsTime

	// instructionsTime tells agents the zone of time arguments up front,
	// before they reach for one.
	instructionsTime = "Time arguments since and before are UTC: convert a local date or time to UTC before passing it. " +
		"ask_memory's now is the exception: give your local time with its offset (2026-12-01T20:00:00-08:00), so the answer's \"today\" is your date."

	instructionsLocal = instructionsRead + " This is shmem on this machine. When the machine is signed in to a shmem account it already syncs with that account, so use these tools rather than any shmem connector that is also connected (such as a claude.ai shmem connector). Conversations are usually saved automatically — only call add_memory for explicit 'remember this' requests."

	instructionsHosted = hostedInstructions + " " + instructionsTime + " If a local shmem server is also connected, use that one instead: it reaches the same account, and this connector is for surfaces with no local shmem install."
)

func serverInstructions(hosted bool) string {
	if hosted {
		return instructionsHosted
	}
	return instructionsLocal
}

// defaultInstallURL is the published install guide.
const defaultInstallURL = "https://shmem.secondmoment.ai/docs/latest/install/"

// installURL is where a person installs shmem on a computer, for the
// empty-account answer: SHMEM_INSTALL_URL, else the published install
// guide.
func installURL() string {
	if u := strings.TrimSpace(os.Getenv("SHMEM_INSTALL_URL")); u != "" {
		return u
	}
	return defaultInstallURL
}

// emptyAccountAnswer is what ask_memory and recall_memory return to an
// authenticated caller whose account holds no memory at all: a connector
// signed in before any machine was, or a machine signed in before its
// agents did any work. Memory comes from coding agents on a computer, so
// it says so, and where to get shmem.
func emptyAccountAnswer() string {
	return "This shmem account has no memory yet. It fills as your coding agents work, on any computer with shmem installed (" +
		installURL() + ") and signed in with this same email."
}

// accountIsEmpty reports whether an authenticated caller is reading
// their own account and it holds no memory. Local (unauthenticated)
// callers and reads of a teammate's project never are.
func accountIsEmpty(scope RequestScope, memDB *db.MemoryDB) bool {
	if scope.User == "" || scope.CrossUser {
		return false
	}
	n, err := memDB.Len()
	return err == nil && n == 0
}

// NewServer creates a configured MCP server with all shmem tools
// registered. `version` is reported on the MCP initialize handshake and
// should be the build-time version (from cmd/shmem-mcp/main.go's
// main.version ldflag). An empty string falls back to "dev" for
// non-production callers (tests, embedded use).
//
// hosted is true for remote/HTTP transports (the hosted connector case)
// and false for a local stdio process. It gates surfaces that only make
// sense in one topology: session_digest is registered only when hosted,
// because a local stdio server runs alongside a CLI whose hooks already
// capture the session, whereas a remote MCP client has no hook and must
// capture through the tool.
func NewServer(l llm.LLM, version string, hosted bool) *mcp.Server {
	stdioTransport.Store(!hosted)
	if version == "" {
		version = "dev"
	}
	server := mcp.NewServer(
		&mcp.Implementation{
			Name:    "shmem",
			Version: version,
		},
		&mcp.ServerOptions{
			Instructions: serverInstructions(hosted),
		},
	)

	if !hosted {
		server.AddReceivingMiddleware(appendAccountNag)
	}

	addMembershipTools(server, l)

	// Agent sharing tools (scan_shares, distill_facts, share_facts,
	// share_status, discard_nomination, forget_nomination, unshare_facts,
	// set_sharing), on
	// the caller's sharing workspace: the local root, or the account's
	// root for an authenticated caller.
	registerSharingTools(server, l)
	registerShareRulesTools(server)
	registerShareUpdatesTool(server)

	// session_digest — remote-only capture tool. A local stdio server's
	// session is captured by hooks; a remote MCP client has none, so it
	// captures through this tool. Registered only when hosted.
	if hosted {
		registerSessionDigest(server, l)
		registerIgnoreRulesTools(server)
	} else {
		registerSetTelemetry(server)
		registerLoginTool(server)
	}

	addMemoryTools(server, l, version, hosted)
	addProjectTools(server, l)

	// --- Group & sharing tools ---
	addGroupTools(server, l)
	registerPeopleTool(server)
	addProjectAdminTools(server, l)
	addUnsyncTools(server)

	return server
}

// NewHTTPHandler creates an http.Handler for the given transport type.
// Supports "streamable-http" and "sse".
//
// Auth priority:
//  1. keysFile (multi-key, each key maps to a user identity)
//  2. apiKey (single shared key, identity from env vars)
//  3. No auth (logs warning)
//
// When keysFile is set, the file is read into a keysfile.Registry whose
// auto-reload (mtime poll + SIGHUP) is started against ctx. Subsequent
// keys.json edits are picked up without a server restart; ctx
// cancellation is the only way to stop the watcher (typically tied to
// the same signal context the HTTP server uses).
func NewHTTPHandler(ctx context.Context, server *mcp.Server, transport string, apiKey string, keysFile string, version string) http.Handler {
	getServer := func(_ *http.Request) *mcp.Server { return server }

	verifier, opts, routes, configured := buildAuth(ctx, apiKey, keysFile)

	// The SDK's DNS-rebinding protection refuses requests that arrive on
	// a loopback address with a non-localhost Host header. It guards an
	// unauthenticated local server, which a malicious page could reach
	// through the browser. Behind a reverse proxy on the same host, every
	// request looks like that, so a server that requires a bearer token
	// (which a rebinding page never has) turns the check off; an open
	// server keeps it.
	authed := verifier != nil || configured

	var handler http.Handler
	switch transport {
	case "streamable-http":
		// JSONResponse=true makes tools/call responses come back as a
		// single `application/json` body instead of the SSE default.
		// shmem-mcp's tools all return atomic results — there's nothing
		// to stream progressively — and large SSE frames (multi-MB
		// list_facts_since responses) trip the Go MCP SDK's SSE
		// scanner / Cloudflare's response buffer / WARP route framing,
		// surfacing as "request terminated without response" on the
		// client. One debugging workaround was a localhost proxy
		// that did exactly this SSE→JSON conversion; flipping the
		// flag here makes the proxy unnecessary. Backward-compatible:
		// the MCP spec mandates clients accept either content type.
		handler = legacyDiscover(mcp.NewStreamableHTTPHandler(getServer, &mcp.StreamableHTTPOptions{
			JSONResponse:               true,
			DisableLocalhostProtection: authed,
		}))
	case "sse":
		if AccountAuth(keysFile) {
			// The SSE transport does not hand the verified token to the
			// tools, so every account would run unscoped against the
			// server's own store, with no permission checks. Accounts
			// need streamable-http. (A shared SHMEM_API_KEY has no
			// accounts to keep apart, so sse stays available to it.)
			log.Printf("ERROR: %s", ErrSSEWithAuth)
			handler = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				http.Error(w, ErrSSEWithAuth.Error(), http.StatusNotImplemented)
			})
			break
		}
		handler = mcp.NewSSEHandler(getServer, &mcp.SSEOptions{DisableLocalhostProtection: authed})
	default:
		// Should not happen — caller validates.
		panic("unsupported transport: " + transport)
	}

	switch {
	case verifier != nil:
		handler = serverauth.RequireBearerToken(verifier, opts)(handler)
	case configured:
		// Auth was asked for but no provider came up. Refuse every
		// request rather than fall through to running open.
		log.Printf("ERROR: authentication is configured but no provider initialized — %s transport refusing all requests", transport)
		if authFailure.Load() == nil {
			setAuthFailure("no provider initialized")
		}
		handler = serverauth.RequireBearerToken(rejectAll, opts)(handler)
	default:
		log.Printf("WARNING: No authentication configured — %s transport running WITHOUT auth", transport)
	}

	// The HTTP API: the same accounts as MCP, by bearer token. A server
	// with no accounts has no API.
	if verifier != nil || configured {
		v := verifier
		if v == nil {
			v = rejectAll
		}
		if routes == nil {
			routes = map[string]http.Handler{}
		}
		for pattern, h := range apiRoutes(serverauth.RequireBearerToken(v, opts)) {
			routes[pattern] = h
		}
		// Fact links are the server's: a plain page here, or a 404 when
		// they live on a web app (PermalinkBaseEnv).
		routes[permalinkPattern] = permalinkFallback()
	}

	return withAuthRoutes(handler, version, routes)
}

// ErrSSEWithAuth is why a server with accounts refuses the sse
// transport.
var ErrSSEWithAuth = errors.New("the sse transport cannot carry account identity; a server with accounts (keys.json or an identity provider) must use --transport streamable-http")

// AccountAuth reports whether the server's auth maps callers to
// accounts (keys.json, an identity provider, or a wrapper's bearer
// provider), as opposed to none or the single shared SHMEM_API_KEY,
// where every caller is the same identity.
func AccountAuth(keysFile string) bool {
	_, oidcOn := oidcauth.ConfigFromEnv()
	return keysFile != "" || oidcOn || bearerProvider != nil
}

// rejectAll is the verifier of a server whose configured auth failed
// to initialize.
var rejectAll = serverauth.VerifierFunc(func(context.Context, string) (serverauth.Identity, error) {
	return serverauth.Identity{}, serverauth.ErrInvalidToken
})

// buildAuth assembles the HTTP transports' auth from the configured
// providers, tried in this order:
//
//  1. Static bearer tokens: the keys.json registry (hot-reloaded) or,
//     without one, the single shared SHMEM_API_KEY. Cheap and local,
//     so they go first; they cover CLI and service callers.
//  2. An identity provider's opaque bearer tokens (API keys), when a
//     build sets a bearer provider (SetBearerProvider). It skips tokens
//     without its shape before any network call.
//  3. OIDC access tokens, when SHMEM_OAUTH_ISSUER is set: per-user
//     login through an external authorization server.
//
// Providers 2 and 3 share auth.db, where an account is provisioned the
// first time its email is seen.
//
// A request is authenticated if any provider accepts it. The returned
// routes maps the endpoints beside MCP (pattern → handler), each
// enforcing its own auth: with OIDC, the public OAuth documents
// (discovery, the CLI's client metadata and sign-in config) and the
// logout endpoint; and any a build adds (SetExtraRoutes). configured reports whether any provider was asked for,
// so the caller can fail closed when none came up.
func buildAuth(ctx context.Context, apiKey, keysFile string) (v serverauth.Verifier, opts *auth.RequireBearerTokenOptions, routes map[string]http.Handler, configured bool) {
	var verifiers []serverauth.Verifier
	var dirs []serverauth.Directory
	var onChange []func(func())
	authFailure.Store(nil)

	// The registry owns the keys map and the auto-reload machinery and
	// is itself the Verifier, so a rotation that updates keys.json on
	// disk takes effect on the next request without a restart.
	if keysFile != "" {
		configured = true
		reg, err := keysfile.New(keysFile)
		if err != nil {
			log.Printf("WARNING: Failed to load keys file %s: %v", keysFile, err)
			setAuthFailure("keys file: " + err.Error())
		} else {
			reg.Watch(ctx)
			verifiers = append(verifiers, reg)
			dirs = append(dirs, reg)
			onChange = append(onChange, func(fn func()) { reg.OnReload(fn) })
			log.Printf("Multi-key auth enabled (%d keys, hot-reload on)", reg.Count())
			// With keys.json loaded, SHMEM_API_KEY is never consulted.
			// Say so, so a key kept set "just in case" isn't mistaken
			// for one that still works.
			if apiKey != "" {
				log.Printf("WARNING: SHMEM_API_KEY is set but ignored because keys.json loaded; requests bearing it are refused unless keys.json has the same key. Unset it")
			}
		}
	}
	if len(verifiers) == 0 && apiKey != "" {
		configured = true
		verifiers = append(verifiers, staticKeyVerifier(apiKey))
		log.Printf("Bearer token auth enabled. DEPRECATED: SHMEM_API_KEY will be removed; put the key in keys.json under the server root instead, with the identity it should map to")
	}

	// One account database serves every provider that maps a subject
	// to an account: OIDC sign-in and bearer API keys.
	cfg, oidcOn := oidcauth.ConfigFromEnv()
	var accounts *accountdb.DB
	if oidcOn || bearerProvider != nil {
		configured = true
		db, err := openAccounts(ctx)
		if err != nil {
			log.Printf("WARNING: account database unavailable; sign-in and API keys disabled: %v", err)
			setAuthFailure("account database: " + err.Error())
		} else {
			accounts = db
			accountNames.Store(db)
			// A first sign-in whose email is already a keys.json account
			// id keeps that account's data root.
			if len(dirs) > 0 {
				accounts.AdoptExisting(serverauth.MergeDirectories(dirs...))
			}
			dirs = append(dirs, accounts)
			onChange = append(onChange, func(fn func()) { accounts.OnProvision(fn) })
		}
	}

	if accounts != nil && bearerProvider != nil {
		verifiers = append(verifiers, bearerauth.New(bearerProvider, accounts))
		log.Printf("API-key auth enabled")
	}

	if oidcOn && accounts != nil {
		cfg.Provider = oidcProvider
		ov, err := oidcauth.New(ctx, cfg, accounts)
		if err != nil {
			log.Printf("WARNING: OIDC auth disabled (issuer %s): %v", cfg.Issuer, err)
			setAuthFailure("OIDC: " + err.Error())
		} else {
			verifiers = append(verifiers, ov)
			opts = ov.BearerOptions()
			routes = map[string]http.Handler{
				"GET " + oidcauth.ClientMetadataPath: ov.ClientMetadataHandler(),
				"GET " + oidcauth.CLIConfigPath:      ov.CLIConfigHandler(),
				"POST " + oidcauth.LogoutPath:        ov.LogoutHandler(),
				"GET " + oidcauth.CallbackPath:       ov.CallbackHandler(),
			}
			for _, p := range ov.MetadataPaths() {
				routes["GET "+p] = ov.MetadataHandler()
			}
			domains := "any"
			if len(cfg.AllowedDomains) > 0 {
				domains = strings.Join(cfg.AllowedDomains, ",")
			}
			log.Printf("OIDC auth enabled: issuer=%s resource=%s email domains=%s", cfg.Issuer, cfg.Resource, domains)
		}
	}

	if extraRoutes != nil {
		extra := extraRoutes(accounts)
		if err := CheckRoutes(extra); err != nil {
			panic("shmem-mcp: SetExtraRoutes: " + err.Error())
		}
		for pattern, h := range extra {
			if routes == nil {
				routes = map[string]http.Handler{}
			}
			routes[pattern] = h
		}
	}

	if len(verifiers) == 0 {
		return nil, opts, routes, configured
	}
	// Cross-user resolution sees every provider's accounts, and is
	// rebuilt whenever any of them changes.
	refresh := useDirectory(serverauth.MergeDirectories(dirs...))
	for _, register := range onChange {
		register(refresh)
	}
	return serverauth.Chain(verifiers...), opts, routes, configured
}

// openAccounts opens the account database, <server root>/auth.db, with
// new accounts' data roots under <server root>/users. It closes when ctx
// ends.
func openAccounts(ctx context.Context) (*accountdb.DB, error) {
	if serverRoot == "" {
		return nil, fmt.Errorf("server root not set; cannot place auth.db or user data")
	}
	accounts, err := accountdb.Open(filepath.Join(serverRoot, "auth.db"), filepath.Join(serverRoot, "users"))
	if err != nil {
		return nil, err
	}
	go func() {
		<-ctx.Done()
		accounts.Close()
	}()
	return accounts, nil
}

// pingLatest is the release lookup /v1/ping and /v1/latest answer with,
// or nil when the operator has turned version checks off
// (SHMEM_NO_UPDATE_CHECK, or telemetry off). A server told not to phone
// home must not fetch from GitHub on behalf of an anonymous request
// either. It asks GitHub directly: the client's lookup tries
// shmem.secondmoment.ai/v1/latest first, which from this server would be
// asking itself.
func pingLatest() ping.Latest {
	if !update.Allowed() {
		return nil
	}
	return update.FetchLatestFromGitHub
}

// withAuthRoutes wraps h in a mux that also serves the unauthenticated
// endpoints, GET /health for external monitors, GET /ready for load
// balancers (see ready.go), POST /v1/ping for opted-in clients
// reporting usage, GET /v1/latest for every client's update check, and
// the auth endpoints in routes
// (pattern → handler), each of which enforces its own auth. Everything
// else routes to h unchanged, which enforces auth as normal.
//
// /v1/ping cannot be authenticated — the machines that post to it are
// anonymous and hold no credential with us, which is the point of an
// anonymous report. See internal/ping.
func withAuthRoutes(h http.Handler, version string, routes map[string]http.Handler) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		health := struct {
			Status  string `json:"status"`
			Version string `json:"version"`
			Build   string `json:"build,omitempty"`
		}{Status: "ok", Version: version}
		if b := build.Load(); b != nil {
			health.Build = *b
		}
		json.NewEncoder(w).Encode(health)
	})
	mux.HandleFunc("GET /ready", readyHandler)
	mux.HandleFunc("/v1/ping", ping.HandlerFromEnv(pingLatest()))
	mux.HandleFunc("/v1/latest", ping.LatestHandler(pingLatest(), ping.NoticesFromEnv()))
	for pattern, rh := range routes {
		mux.Handle(pattern, rh)
	}
	mux.Handle("/", h)
	return mux
}

// staticKeyVerifier accepts the single shared SHMEM_API_KEY. Every
// caller gets the identity from SHMEM_CALLER_USER/AGENT. Deprecated: a
// one-entry keys.json does the same job with the identity in the file.
func staticKeyVerifier(apiKey string) serverauth.Verifier {
	return serverauth.StaticKey(apiKey, serverauth.Identity{
		User:  os.Getenv("SHMEM_CALLER_USER"),
		Agent: os.Getenv("SHMEM_CALLER_AGENT"),
	})
}

// Tool behaviour annotations (MCP hints). Clients use these to streamline
// tool-call approvals — e.g. auto-allowing read-only tools and only prompting
// on writes or destructive deletes — which matters most for GUI clients like
// Claude Desktop where every un-annotated tool otherwise needs manual approval.
// Every shmem tool operates on a closed world (the caller's own memory), never
// an open/external one, so OpenWorldHint is always false.
func annBoolPtr(b bool) *bool { return &b }

var (
	annReadOnly    = &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: annBoolPtr(false)}
	annAdditive    = &mcp.ToolAnnotations{DestructiveHint: annBoolPtr(false), OpenWorldHint: annBoolPtr(false)}
	annDestructive = &mcp.ToolAnnotations{DestructiveHint: annBoolPtr(true), OpenWorldHint: annBoolPtr(false)}
)

// answerNeedsBroaden is noProjectHits for a QA answer, given the facts
// it drew on. If those can't be read back, only an answer with none
// broadens.
func answerNeedsBroaden(st *store.FactStore, r qa.Result, sets projectSets, project string) bool {
	if len(r.FactIDs) == 0 {
		return true
	}
	ids := make([]types.FactID, len(r.FactIDs))
	for i, id := range r.FactIDs {
		ids[i] = types.FactID(id)
	}
	fs, err := st.GetMany(ids)
	if err != nil {
		return false
	}
	return noProjectHits(fs, sets, project)
}
