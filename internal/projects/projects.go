// Package projects provides project management for shmem.
//
// Projects provide isolated memory namespaces. Each project is a self-contained
// MemoryDB instance with its own facts, indexes, and configuration.
//
// Storage layout:
//
//	~/.shmem/
//	├── projects.json          # Optional registry with metadata
//	└── projects/
//	    ├── default/           # The default project
//	    │   ├── db.json
//	    │   ├── facts/
//	    │   └── tree/
//	    └── my-project/
//	        └── ...
package projects

import (
	"encoding/json"
	"errors"
	"fmt"
	"github.com/second-moment-ai/shmem/internal/accountdb"
	"github.com/second-moment-ai/shmem/internal/config"
	"github.com/second-moment-ai/shmem/internal/permissions"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/second-moment-ai/shmem/internal/projectname"
	"github.com/second-moment-ai/shmem/internal/storeloc"
	"github.com/second-moment-ai/shmem/internal/warn"
)

const (
	// DefaultProject is the name of the default project.
	DefaultProject = projectname.DefaultProject

	// MaxNameLength is the maximum allowed project name length.
	MaxNameLength = 64
)

// The default project's name and helpers live in internal/projectname,
// which internal/store imports instead of this package; see that package
// for the rules. These forward to it under the same names.

// IsDefault reports whether name identifies the default project: true
// for "" and for "default".
func IsDefault(name string) bool { return projectname.IsDefault(name) }

// IsSharedSpace reports whether a project tag is another account's
// space shared into this store ("owner/name").
func IsSharedSpace(name string) bool { return projectname.IsSharedSpace(name) }

// DisplayName is the name to show for a project tag: "default" for the
// store's "", any other tag as given.
func DisplayName(tag string) string { return projectname.DisplayName(tag) }

// ShareTargetError refuses the default project as a share target, and
// is nil for any other name.
func ShareTargetError(name string) error { return projectname.ShareTargetError(name) }

// FoldCounts merges the "" key of a tag → fact-count map into "default"
// and drops projects with no facts. The input is left unchanged.
func FoldCounts(counts map[string]int) map[string]int { return projectname.FoldCounts(counts) }

// projectNameRe validates project names: lowercase alphanumeric + hyphens,
// cannot start or end with hyphen.
var projectNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*[a-z0-9]$|^[a-z0-9]$`)

// ProjectInfo holds information about a project.
type ProjectInfo struct {
	Name        string
	Path        string
	FactCount   int
	Description string
	CreatedAt   time.Time
	Private     bool
}

// Errors
var (
	ErrInvalidName   = errors.New("invalid project name")
	ErrNotFound      = errors.New("project not found")
	ErrAlreadyExists = errors.New("project already exists")
	ErrDeleteDefault = errors.New("cannot delete the default project")
)

// ActiveLocation is where this process's account keeps its stores: the
// shmem root and the active fact database.
func ActiveLocation() storeloc.Location {
	return storeloc.Location{Root: GetShmemRoot(), DBPath: GetActiveDBPath()}
}

// LocationOf is where the account rooted at root keeps its stores. The
// fact database is root/db, except that SHMEM_DB_PATH moves it for this
// process's own root. An empty root stays empty, so opening it fails.
func LocationOf(root string) storeloc.Location {
	if root == "" {
		return storeloc.Location{}
	}
	loc := storeloc.Location{Root: root, DBPath: filepath.Join(root, "db")}
	if override := DBPathOverride(); override != "" && filepath.Clean(root) == filepath.Clean(GetShmemRoot()) {
		loc.DBPath = override
	}
	return loc
}

// GetShmemRoot returns the root shmem directory.
// Uses SHMEM_ROOT env var if set, otherwise ~/.shmem.
func GetShmemRoot() string {
	if root := os.Getenv("SHMEM_ROOT"); root != "" {
		return root
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".shmem")
}

// GetProjectsRoot returns the projects directory.
func GetProjectsRoot() string {
	return filepath.Join(GetShmemRoot(), "projects")
}

// GetUnifiedDBPath returns the directory holding the unified shmem database
// (per the unified-memory-model — one DB for all projects, with project as a
// column). This is the canonical write/read target once #62 lands; existing
// per-project directories under GetProjectsRoot() coexist during migration.
//
// Returns "<root>/db", which the store package opens as a normal FactStore
// (creating "<root>/db/shmem.db" inside).
func GetUnifiedDBPath() string {
	return filepath.Join(GetShmemRoot(), "db")
}

// RegistryState and LocalOnlyState name the account state this package
// keeps: rows of the account database's state table, under the names
// their files had in older releases (see accountdb.ReadState).
const (
	RegistryState  = "projects.json"
	LocalOnlyState = localOnlyFile
)

// ValidateProjectName validates a project name.
func ValidateProjectName(name string) error {
	if name == "" {
		return fmt.Errorf("%w: project name cannot be empty", ErrInvalidName)
	}
	if len(name) > MaxNameLength {
		return fmt.Errorf("%w: project name cannot exceed %d characters", ErrInvalidName, MaxNameLength)
	}
	if !projectNameRe.MatchString(name) {
		return fmt.Errorf(
			"%w: must be lowercase alphanumeric with hyphens, cannot start or end with hyphen: %q",
			ErrInvalidName, name,
		)
	}
	return nil
}

// GetProjectPath returns the path to a project directory (may not exist).
func GetProjectPath(name string) (string, error) {
	if err := ValidateProjectName(name); err != nil {
		return "", err
	}
	return filepath.Join(GetProjectsRoot(), name), nil
}

// ProjectExists checks if a project exists by looking for db.json or facts/.
func ProjectExists(name string) bool {
	path, err := GetProjectPath(name)
	if err != nil {
		return false
	}
	if _, err := os.Stat(filepath.Join(path, "db.json")); err == nil {
		return true
	}
	if info, err := os.Stat(filepath.Join(path, "facts")); err == nil && info.IsDir() {
		return true
	}
	return false
}

// ListProjects returns all projects sorted by name.
func ListProjects() ([]ProjectInfo, error) {
	projectsRoot := GetProjectsRoot()
	entries, err := os.ReadDir(projectsRoot)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read projects dir: %w", err)
	}

	registry := loadRegistry()

	var projects []ProjectInfo
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		name := entry.Name()
		if err := ValidateProjectName(name); err != nil {
			continue
		}

		path := filepath.Join(projectsRoot, name)

		// Check if it's a valid project (has db.json or facts/)
		dbExists := fileExists(filepath.Join(path, "db.json"))
		factsExists := dirExists(filepath.Join(path, "facts"))
		if !dbExists && !factsExists {
			continue
		}

		// Get fact count from SQLite or fallback
		factCount := countFacts(path)

		// Get metadata from registry
		meta, _ := registry.Projects[name]

		info := ProjectInfo{
			Name:        name,
			Path:        path,
			FactCount:   factCount,
			Description: meta.Description,
			Private:     meta.Private,
		}
		if meta.CreatedAt != "" {
			if t, err := time.Parse(time.RFC3339Nano, meta.CreatedAt); err == nil {
				info.CreatedAt = t
			} else if t, err := time.Parse(time.RFC3339, meta.CreatedAt); err == nil {
				info.CreatedAt = t
			}
		}
		projects = append(projects, info)
	}

	sort.Slice(projects, func(i, j int) bool {
		return projects[i].Name < projects[j].Name
	})
	return projects, nil
}

// CreateProject creates a new project config directory and registers
// the tag in the registry. In the unified-memory model the directory
// is config-only (home of any per-tag .shmemignore) — storage lives at
// GetActiveDBPath(). The dir's db.json is preserved as a presence
// marker so legacy recognition (ListProjects, ProjectExists) keeps
// working, but the misleading facts/ subdirectory is no longer created.
func CreateProject(name, description string) (string, error) {
	if err := ValidateProjectName(name); err != nil {
		return "", err
	}

	path, _ := GetProjectPath(name)

	// Atomic create: os.Mkdir fails if the directory already exists,
	// avoiding TOCTOU race between Stat and MkdirAll.
	if err := os.Mkdir(path, 0700); err != nil {
		if os.IsExist(err) {
			return "", fmt.Errorf("%w: %q", ErrAlreadyExists, name)
		}
		// Parent directory may not exist
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			return "", fmt.Errorf("create projects dir: %w", err)
		}
		if err := os.Mkdir(path, 0700); err != nil {
			if os.IsExist(err) {
				return "", fmt.Errorf("%w: %q", ErrAlreadyExists, name)
			}
			return "", fmt.Errorf("create project dir: %w", err)
		}
	}

	// Presence marker for legacy recognition (ListProjects, ProjectExists).
	// In the unified-memory model this directory is config-only — fact
	// storage lives at GetActiveDBPath(). The marker explicitly says so,
	// rather than the legacy "stats" / "config" structure that used to
	// imply per-project storage.
	marker := map[string]any{
		"version":     "2.0",
		"config_only": true,
		"note":        "Per-project config dir for the unified-memory model. Fact storage lives at " + config.RootLabel("db") + string(filepath.Separator) + ". This dir is the home for per-tag .shmemignore rules.",
		"created_at":  time.Now().Format(time.RFC3339Nano),
	}
	data, _ := json.MarshalIndent(marker, "", "  ")
	if err := os.WriteFile(filepath.Join(path, "db.json"), data, 0600); err != nil {
		return "", fmt.Errorf("write db.json marker: %w", err)
	}

	// Update registry
	updateRegistry(name, registryMeta{
		CreatedAt:   time.Now().Format(time.RFC3339Nano),
		Description: description,
	})

	return path, nil
}

// DeleteProject removes a project directory and its registry entry.
func DeleteProject(name string) error {
	if err := ValidateProjectName(name); err != nil {
		return err
	}
	if name == DefaultProject {
		return ErrDeleteDefault
	}

	path, _ := GetProjectPath(name)

	// Use Lstat to detect symlinks — do not follow symlinks with RemoveAll
	info, err := os.Lstat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("%w: %q", ErrNotFound, name)
		}
		return fmt.Errorf("stat project: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("refusing to delete symlink project %q", name)
	}

	// The grants first: a directory that is gone while its grants remain
	// would share a later project of the same name.
	if err := permissions.DropProjectPermissions(path); err != nil {
		return err
	}
	if err := os.RemoveAll(path); err != nil {
		return fmt.Errorf("remove project dir: %w", err)
	}

	// Clean up registry
	return changeRegistry(func(reg *registry) error {
		delete(reg.Projects, name)
		return nil
	})
}

// GetProjectInfo returns detailed info about a project.
func GetProjectInfo(name string) (ProjectInfo, error) {
	if err := ValidateProjectName(name); err != nil {
		return ProjectInfo{}, err
	}
	if !ProjectExists(name) {
		return ProjectInfo{}, fmt.Errorf("%w: %q", ErrNotFound, name)
	}

	projects, err := ListProjects()
	if err != nil {
		return ProjectInfo{}, err
	}
	for _, p := range projects {
		if p.Name == name {
			return p, nil
		}
	}
	return ProjectInfo{}, fmt.Errorf("%w: %q", ErrNotFound, name)
}

// EnsureDefaultProject ensures the default project exists.
// Returns the path to the default project directory.
func EnsureDefaultProject() (string, error) {
	projectsRoot := GetProjectsRoot()
	defaultPath := filepath.Join(projectsRoot, DefaultProject)

	// Already exists
	if _, err := os.Stat(defaultPath); err == nil {
		return defaultPath, nil
	}

	// Create projects directory
	if err := os.MkdirAll(projectsRoot, 0700); err != nil {
		return "", fmt.Errorf("create projects dir: %w", err)
	}

	// Check for old layout migration (~/.shmem/default/ -> ~/.shmem/projects/default/)
	oldDefault := filepath.Join(GetShmemRoot(), "default")
	if info, err := os.Stat(oldDefault); err == nil && info.IsDir() {
		if fileExists(filepath.Join(oldDefault, "db.json")) {
			if err := os.Rename(oldDefault, defaultPath); err != nil {
				return "", fmt.Errorf("migrate default project: %w", err)
			}
			updateRegistry(DefaultProject, registryMeta{
				CreatedAt:   time.Now().Format(time.RFC3339Nano),
				Description: "Default project (migrated)",
			})
			return defaultPath, nil
		}
	}

	// Create fresh default project
	path, err := CreateProject(DefaultProject, "Default project")
	if err != nil {
		return "", err
	}
	fmt.Fprintf(os.Stderr, "Created memory database at %s\n", path)
	return path, nil
}

// SuppressShmemProjectWarning silences the SHMEM_PROJECT deprecation
// warning. The shmem-mcp binary sets this at startup because env-var
// configuration is the canonical mechanism for MCP server instances —
// the deprecation only applies to the `shmem` CLI.
var SuppressShmemProjectWarning bool

var shmemProjectWarnOnce sync.Once

// WarnIfShmemProjectDeprecated emits a one-shot stderr warning if
// SHMEM_PROJECT is set in the environment AND the suppress flag is not
// set. The shmem CLI calls this at startup (before any command runs)
// so the warning lands cleanly on stderr and can't interleave with
// stdout output of pipe-sensitive commands like `query --ids | head -1`.
//
// Safe to call multiple times — only the first invocation prints.
func WarnIfShmemProjectDeprecated() {
	if SuppressShmemProjectWarning {
		return
	}
	if os.Getenv("SHMEM_PROJECT") == "" {
		return
	}
	// If the user already migrated and is using SHMEM_DEFAULT_PROJECT,
	// SHMEM_PROJECT will be ignored — no need to nag them about it.
	if os.Getenv("SHMEM_DEFAULT_PROJECT") != "" {
		return
	}
	shmemProjectWarnOnce.Do(func() {
		fmt.Fprintf(os.Stderr,
			"shmem: warning: SHMEM_PROJECT is deprecated for the `shmem` CLI; use SHMEM_DEFAULT_PROJECT in %s instead, or place a .shmem/project marker in your project directory. (SHMEM_PROJECT is still the right config mechanism for shmem-mcp.)\n", config.EnvFileLabel())
	})
}

// resolveGlobalProjectName returns the project name from global config
// (no cwd marker), running through the deprecation-aware resolution:
//
//  1. SHMEM_DEFAULT_PROJECT — the canonical "global mode" key, set in
//     ~/.shmem/.env or the shell environment.
//  2. SHMEM_PROJECT — deprecated for the CLI but still honored for one
//     release cycle. The deprecation warning is emitted eagerly at CLI
//     startup via WarnIfShmemProjectDeprecated rather than lazily here,
//     so it can't interleave with command stdout output.
//  3. Empty string (caller falls back to DefaultProject).
func resolveGlobalProjectName() string {
	if name := os.Getenv("SHMEM_DEFAULT_PROJECT"); name != "" {
		return name
	}
	if name := os.Getenv("SHMEM_PROJECT"); name != "" {
		return name
	}
	return ""
}

// GetCurrentProject returns the current project name.
//
// Resolution order:
//
//  1. .shmem/project marker file walk-up from cwd
//  2. SHMEM_DEFAULT_PROJECT env var (or ~/.shmem/.env config key)
//  3. SHMEM_PROJECT env var (deprecated; warns once)
//  4. DefaultProject
//
// The marker file wins over global config so per-directory routing
// stays predictable for users with global "default project" set.
func GetCurrentProject() string {
	name, _ := ResolveProjectWithSource("")
	return name
}

// GetCurrentProjectFromCwd resolves the project from an explicit cwd
// (e.g. the `cwd` field of a Claude Code hook JSON payload).
//
// Order: walk up from cwd → SHMEM_DEFAULT_PROJECT → SHMEM_PROJECT
// (deprecated) → DefaultProject. If cwd is empty the function behaves
// like GetCurrentProject.
func GetCurrentProjectFromCwd(cwd string) string {
	name, _ := ResolveProjectWithSource(cwd)
	return name
}

// ProjectSource says which step of project resolution chose a project.
type ProjectSource string

const (
	// SourceMarker: a .shmem/project marker found walking up from cwd.
	SourceMarker ProjectSource = "marker"
	// SourceEnv: SHMEM_DEFAULT_PROJECT, or the deprecated SHMEM_PROJECT.
	SourceEnv ProjectSource = "env"
	// SourceFallback: nothing chose one, so DefaultProject.
	SourceFallback ProjectSource = "fallback"
	// SourceScope: scoped mode's list (internal/scope), which names the
	// project for a folder on it.
	SourceScope ProjectSource = "scope"
)

// ResolveProjectWithSource resolves the project for cwd exactly as
// GetCurrentProjectFromCwd does (an empty cwd means the process's working
// directory) and also reports which step chose it.
func ResolveProjectWithSource(cwd string) (string, ProjectSource) {
	if cwd == "" {
		if wd, err := os.Getwd(); err == nil {
			cwd = wd
		}
	}
	if cwd != "" {
		if name, ok := findProjectFromDir(cwd); ok {
			return name, SourceMarker
		}
	}
	if name := resolveGlobalProjectName(); name != "" {
		return name, SourceEnv
	}
	return DefaultProject, SourceFallback
}

// findProjectFromDir walks up from dir looking for a .shmem/project file,
// stopping at the filesystem root. Returns the project name and true for
// the first marker ReadMarker accepts; a marker it refuses is passed
// over as if absent, with a warning so the fallback isn't silent.
func findProjectFromDir(dir string) (string, bool) {
	for {
		name, err := ReadMarker(dir)
		if err == nil {
			return name, true
		}
		if !errors.Is(err, ErrNoMarker) {
			warn.Warnf("project", "ignoring project marker: %v", err)
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", false
		}
		dir = parent
	}
}

// GetCurrentProjectPath returns the path to the current project.
// Ensures the default project exists if using the default.
//
// Deprecated: in the unified-memory model (#62), reads/writes target the
// single unified DB at GetUnifiedDBPath() and tag facts with a project
// NAME via ResolveProjectTag. Use GetActiveDBPath + ResolveProjectTag for
// new code. This function is preserved for project-management commands
// (admin project create/list/delete/merge) that still operate on the
// per-project directories.
func GetCurrentProjectPath() (string, error) {
	return resolveProjectPath(GetCurrentProject())
}

// GetCurrentProjectPathFromCwd is the cwd-aware variant; see
// GetCurrentProjectFromCwd for the resolution order.
//
// Deprecated: see GetCurrentProjectPath.
func GetCurrentProjectPathFromCwd(cwd string) (string, error) {
	return resolveProjectPath(GetCurrentProjectFromCwd(cwd))
}

// GetActiveDBPath returns the directory containing the active shmem DB.
// This is the canonical entry point for reads and writes in the unified-
// memory model (#62).
//
// Resolution:
//  1. If SHMEM_DB_PATH is set, use it (explicit override; lets power
//     users aim at any DB — custom location, a scratch store, etc.).
//  2. Otherwise, return the unified DB path (GetUnifiedDBPath()).
//
// Project resolution (the marker file walk-up, SHMEM_PROJECT) only
// affects the project TAG on writes, not the DB path. See
// ResolveProjectTag.
func GetActiveDBPath() string {
	if p := DBPathOverride(); p != "" {
		return p
	}
	return GetUnifiedDBPath()
}

// DBPathOverride returns the explicit database-path override, or "" when
// none is set. SHMEM_DB_PATH is the current name; SHMEM_TREE_PATH is the
// deprecated one and warns once per process when it is what supplied the
// value.
//
// The old name dates from the MTree page-file engine removed in v0.2.28 —
// there is no tree, and the path names a directory holding a SQLite
// database. Per docs/site/content/compatibility.md, a documented variable
// gets a warning naming its replacement and two minor releases before
// removal.
func DBPathOverride() string {
	if p := os.Getenv("SHMEM_DB_PATH"); p != "" {
		return p
	}
	if p := os.Getenv("SHMEM_TREE_PATH"); p != "" {
		warn.Warnf("config", "SHMEM_TREE_PATH is deprecated; use SHMEM_DB_PATH instead (same meaning, current name). SHMEM_TREE_PATH will be removed two minor releases from v0.3.7.")
		return p
	}
	return ""
}

// GlobalScopeValue is the SHMEM_DEFAULT_PROJECT value meaning "do not
// auto-scope reads to a project" rather than naming a project tag.
//
// It is uppercase deliberately. projectNameRe requires lowercase, so "ALL"
// can never be a legal project name and the sentinel cannot collide with a
// real project — which "global" could, since it is a perfectly valid name
// someone may already have created. Reserving a legal name would silently
// widen a user's read scope from one project to all of them, and silent
// scope-widening across projects is the worst failure this variable could
// have.
const GlobalScopeValue = "ALL"

// GlobalScopeRequested reports whether the user has asked for unscoped reads.
//
// SHMEM_DEFAULT_PROJECT=ALL is the current spelling: one variable answers
// "which project do reads default to", with a reserved value for "none".
// SHMEM_DEFAULT_SCOPE=global is the deprecated spelling and warns once per
// process.
//
// Callers must consult this BEFORE the .shmem/project marker walk, so that
// asking for unscoped reads overrides a marker — which is how
// SHMEM_DEFAULT_SCOPE has always behaved.
func GlobalScopeRequested() bool {
	if os.Getenv("SHMEM_DEFAULT_PROJECT") == GlobalScopeValue {
		return true
	}
	if os.Getenv("SHMEM_DEFAULT_SCOPE") == "global" {
		warn.Warnf("config", "SHMEM_DEFAULT_SCOPE is deprecated; set SHMEM_DEFAULT_PROJECT=ALL instead (one variable for which project reads default to, with ALL meaning none). SHMEM_DEFAULT_SCOPE will be removed two minor releases from v0.3.7.")
		return true
	}
	return false
}

// ResolveProjectTag returns the project name to stamp on new facts via
// the existing walk-up resolution. Empty string is allowed and means "no
// project tag" (the global default in the unified model). The current
// implementation never returns empty — it falls back to DefaultProject —
// which preserves existing behavior in the unified DB world.
func ResolveProjectTag() string {
	return GetCurrentProject()
}

// FindProjectMarker walks up from the current working directory looking
// for a .shmem/project marker file. Returns (tag, true) when one is
// found, ("", false) otherwise. Distinct from ResolveProjectTag, which
// falls through to SHMEM_DEFAULT_PROJECT and finally the bare
// DefaultProject string — useful when callers need to distinguish
// "user explicitly scoped this directory" from "no signal at all."
func FindProjectMarker() (string, bool) {
	cwd, err := os.Getwd()
	if err != nil {
		return "", false
	}
	return findProjectFromDir(cwd)
}

// ResolveProjectTagFromCwd is the cwd-aware variant for hooks, which
// receive an explicit cwd in their JSON payload. See
// GetCurrentProjectFromCwd for resolution order.
func ResolveProjectTagFromCwd(cwd string) string {
	return GetCurrentProjectFromCwd(cwd)
}

// HasLegacyPerProjectDBs reports whether ~/.shmem/projects/<name>/facts/shmem.db
// exists for any project. Used by `shmem admin status` to nudge users to
// run `shmem admin migrate-to-unified` if they're on the new binary but
// haven't migrated their historical data yet.
func HasLegacyPerProjectDBs() bool {
	entries, err := os.ReadDir(GetProjectsRoot())
	if err != nil {
		return false
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		if strings.HasPrefix(e.Name(), ".") || strings.Contains(e.Name(), ".migrated.") || strings.HasSuffix(e.Name(), ".bak") {
			continue
		}
		if _, err := os.Stat(filepath.Join(GetProjectsRoot(), e.Name(), "facts", "shmem.db")); err == nil {
			return true
		}
	}
	return false
}

func resolveProjectPath(name string) (string, error) {
	if name == DefaultProject {
		return EnsureDefaultProject()
	}
	path, err := GetProjectPath(name)
	if err != nil {
		return "", err
	}
	if _, err := os.Stat(path); os.IsNotExist(err) {
		return "", fmt.Errorf("%w: %q — create it with: shmem project create %s",
			ErrNotFound, name, name)
	}
	return path, nil
}

// --- Registry helpers ---

type registry struct {
	Version  string                  `json:"version"`
	Projects map[string]registryMeta `json:"projects"`
}

type registryMeta struct {
	CreatedAt   string `json:"created_at,omitempty"`
	Description string `json:"description,omitempty"`
	Private     bool   `json:"private,omitempty"`
}

// loadRegistry reads the registry for a reader: one that cannot be read
// is empty.
func loadRegistry() registry {
	reg, _ := readRegistry()
	return reg
}

// readRegistry reads the registry and says when it could not be read,
// for a caller about to change it: saving a change made to an empty
// stand-in would drop every other project's entry.
func readRegistry() (registry, error) {
	empty := registry{Version: "1.0.0", Projects: make(map[string]registryMeta)}
	data, ok, err := accountdb.ReadState(LocationOf(GetShmemRoot()), RegistryState)
	if err != nil {
		return empty, fmt.Errorf("read the project registry: %w", err)
	}
	if !ok {
		return empty, nil
	}
	var reg registry
	if err := json.Unmarshal(data, &reg); err != nil {
		return empty, nil
	}
	if reg.Projects == nil {
		reg.Projects = make(map[string]registryMeta)
	}
	return reg, nil
}

// changeRegistry applies fn to the registry and saves it. A registry
// that cannot be read is left as it is.
func changeRegistry(fn func(*registry) error) error {
	reg, err := readRegistry()
	if err != nil {
		return err
	}
	if err := fn(&reg); err != nil {
		return err
	}
	return saveRegistry(reg)
}

func saveRegistry(reg registry) error {
	data, err := json.MarshalIndent(reg, "", "  ")
	if err != nil {
		return err
	}
	if err := accountdb.WriteState(LocationOf(GetShmemRoot()), RegistryState, data); err != nil {
		return fmt.Errorf("save the project registry: %w", err)
	}
	return nil
}

func updateRegistry(name string, meta registryMeta) {
	_ = changeRegistry(func(reg *registry) error {
		reg.Projects[name] = meta
		return nil
	})
}

// IsProjectPrivate reports whether the named project has the private flag set.
func IsProjectPrivate(name string) bool {
	reg := loadRegistry()
	meta, ok := reg.Projects[name]
	if !ok {
		return false
	}
	return meta.Private
}

// PrivateProjectNames returns the names of all private-flagged projects.
// Callers keep these projects' memory out of other projects' results, so
// when the registry cannot be read it names every project there is: none
// can then be told from a private one.
func PrivateProjectNames() []string {
	reg, err := readRegistry()
	if err != nil {
		dirs, _ := os.ReadDir(filepath.Join(GetShmemRoot(), "projects"))
		var names []string
		for _, d := range dirs {
			if d.IsDir() {
				names = append(names, d.Name())
			}
		}
		return names
	}
	var names []string
	for name, meta := range reg.Projects {
		if meta.Private {
			names = append(names, name)
		}
	}
	return names
}

// SetProjectPrivate sets or clears the private flag for a project.
// Returns ErrNotFound if the project doesn't exist in the registry.
func SetProjectPrivate(name string, private bool) error {
	return changeRegistry(func(reg *registry) error {
		meta, ok := reg.Projects[name]
		if !ok {
			return fmt.Errorf("%w: %q", ErrNotFound, name)
		}
		meta.Private = private
		reg.Projects[name] = meta
		return nil
	})
}

// --- File/dir helpers ---

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

func dirExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

// countFacts tries to count facts. Returns 0 if the count can't be determined.
// For the Go version, the store is SQLite, so we query it directly.
func countFacts(projectPath string) int {
	dbPath := filepath.Join(projectPath, "facts", "shmem.db")
	if !fileExists(dbPath) {
		return 0
	}

	// We could open SQLite here, but to avoid importing the sqlite driver
	// just for counting, we'll try reading db.json stats instead.
	data, err := os.ReadFile(filepath.Join(projectPath, "db.json"))
	if err != nil {
		return 0
	}
	var meta map[string]any
	if err := json.Unmarshal(data, &meta); err != nil {
		return 0
	}
	if stats, ok := meta["stats"].(map[string]any); ok {
		inserts, _ := stats["inserts"].(float64)
		deletes, _ := stats["deletes"].(float64)
		return int(inserts - deletes)
	}
	return 0
}
