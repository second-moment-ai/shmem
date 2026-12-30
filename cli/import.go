package cli

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/second-moment-ai/shmem/internal/config"
	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/ignore"
	"github.com/second-moment-ai/shmem/internal/injected"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/telemetry"
	"github.com/second-moment-ai/shmem/internal/types"
)

func newImportCmd() *cobra.Command {
	var from string
	var importDir string
	var claudeProject string
	var sinceStr string
	var dryRun bool
	var targetProject string
	var includeExts string
	var ghRepos []string
	var ghOrg string
	var ghPerRepo bool
	var autoMode bool
	var agwDB string
	var agwLimit int
	var agwIncludeSystem bool
	var museChat string
	var museWatermarkPath string
	var museMidTurn bool

	cmd := &cobra.Command{
		Use:   "import",
		Short: "Import conversations and files from external sources into shmem",
		Long: `Import data from AI tools or local files into shmem memory.

Sources:
  claude-code    Import from Claude Code transcripts (~/.claude/projects/)
  cursor         Import from Cursor IDE chat history (~/Library/Application Support/Cursor/User/)
  codex-cli      Import from OpenAI Codex CLI rollouts (~/.codex/sessions/, or $CODEX_HOME)
  copilot-cli    Import from GitHub Copilot CLI sessions (~/.copilot/session-state/, or $COPILOT_HOME)
  cline          Import from Cline (VS Code extension; saoudrizwan.claude-dev globalStorage)
  opencode       Import from OpenCode chat history (~/.local/share/opencode/opencode.db, or $XDG_DATA_HOME)
  chatgpt        Import from a ChatGPT export zip (one-shot; ~/Downloads/chat-data*.zip auto-detected)
  files          Import from .md / .txt / configurable files and directories
  snapshot       Load a memory snapshot (NDJSON, one fact per line) from a file, or -
                 for stdin, keeping each fact's original date and metadata
  github         Import the PRs and issues the auth'd user authored, with their own
                 comments on them, via the gh CLI (not reviews on others' PRs)
  agentgateway   Import LLM conversations from an agentgateway request-log database
                 (--db); recovers conversations, not tool calls
  muse           Import Muse chat history: the pages the Muse agent gets from its
                 history API, saved as-is, or items one per line. Each item is dated
                 from itself and keyed by chat and seq, so re-importing is a no-op

Examples:
  # One-shot: probe everything on disk and run every importer that needs
  # no extra configuration. Sources that require their own flags (github)
  # are detected and printed as a manual step, not imported — run those
  # yourself. This is what shmem init offers at the end of setup.
  shmem import --auto

  # Backfill an agentgateway request-log store, newest 30 days, preview only
  shmem import --from agentgateway --db ./agw-logs.db --since 2026-08-10 --dry-run

  # Per-Claude-project (default)
  shmem import --from claude-code

  # All Claude history into one shmem project
  shmem import --from claude-code --project mywork

  # Per-Cursor-workspace (default — one shmem project per workspace folder)
  shmem import --from cursor

  # All Cursor history into one shmem project
  shmem import --from cursor --project mywork

  # All Codex CLI rollouts, routed per-cwd into shmem projects
  shmem import --from codex-cli

  # Codex rollouts from the last week into a single project
  shmem import --from codex-cli --since 2026-04-21 --project mywork

  # All GitHub Copilot CLI sessions, routed per-cwd into shmem projects
  shmem import --from copilot-cli

  # OpenCode sessions (all route to default project; use --project to override)
  shmem import --from opencode

  # OpenCode sessions from a specific date into a project
  shmem import --from opencode --since 2026-01-01 --project mywork

  # Per-Cline-task (default — one shmem project per detected workspace)
  shmem import --from cline

  # All Cline history into one shmem project
  shmem import --from cline --project mywork

  # Load a project's memory snapshot (NDJSON) into a project of its own
  shmem import --from snapshot shmem-history.ndjson --project shmem-history

  # ChatGPT export (auto-detect chat-data*.zip in ~/Downloads/)
  shmem import --from chatgpt

  # Explicit ChatGPT export path
  shmem import --from chatgpt ~/Downloads/chat-data-2026-06.zip --project mywork

  # Muse chat items written by the Muse capture job
  shmem import --from muse --project muse-main ` + config.RootLabel("muse", "pending.json") + `

  # Files / dirs into the current project
  shmem import --from files ~/notes ~/docs

  # Pipe-friendly: paths from find / xargs
  find ~/notes -name '*.md' | xargs shmem import --from files --project notes

  # Or via stdin (no positional args → read newline-separated paths)
  find ~/notes -name '*.md' | shmem import --from files --project notes

  # Only the sessions that ran in this folder, from every agent
  shmem import --dir .
  shmem import --from codex-cli --dir ~/work/api

  # Filter by extension
  shmem import --from files --include .md,.org ~/notes

  # GitHub PRs and issues authored by the auth'd user
  shmem import --from github
  shmem import --from github --since 2025-01-01
  shmem import --from github --repo owner/repo --repo other/repo
  shmem import --from github --org my-org --per-repo`,
		RunE: func(cmd *cobra.Command, args []string) error {
			// --auto: probe everything we can detect on disk and run
			// each importer with per-source-default routing. The
			// detect+offer block in `shmem init` points here as the
			// one-command bootstrap for new users.
			// With nothing said about what to import, it is this folder's
			// history, from every agent: `shmem import` is
			// `shmem import --dir .`.
			if from == "" && !autoMode && importDir == "" && len(args) == 0 {
				importDir = "."
				defer func() { importDir = "" }()
				fmt.Println("Importing this folder's past sessions from every agent (shmem import --dir .). For everything on this machine: shmem import --auto")
			}
			filter, err := newImportFilter(importDir)
			// A snapshot restores memory as it was exported and is not
			// checked against the list, so a list that can't be read
			// (the reason to restore, perhaps) doesn't stop it.
			if err != nil && (from != "snapshot" || importDir != "") {
				return err
			}
			importScope = filter
			defer func() { importScope = importFilter{} }()
			// In scoped mode --project names a project on the list,
			// whatever the source.
			if filter.scoped.Scoped && targetProject != "" && from != "snapshot" && !filter.scoped.Has(targetProject) {
				return fmt.Errorf("shmem is in scoped mode and %q isn't a project on its list. To add one: shmem init, in its folder", targetProject)
			}
			// --dir alone means every agent's history for that folder.
			if importDir != "" && from == "" {
				autoMode = true
			}
			if autoMode {
				if from != "" {
					return fmt.Errorf("--auto cannot be combined with --from (use one or the other)")
				}
				autoImport.dryRun, autoImport.project = dryRun, targetProject
				if sinceStr != "" {
					if autoImport.since, err = parseTimeArg(sinceStr); err != nil {
						return fmt.Errorf("invalid --since: %w", err)
					}
				}
				defer func() { autoImport.since, autoImport.dryRun, autoImport.project = time.Time{}, false, "" }()
				probes := probeImportSources()
				if len(probes) == 0 {
					fmt.Fprintln(os.Stderr, "shmem import --auto: nothing detected on disk to import.")
					return nil
				}
				return runAllImports(probes, os.Stdout)
			}
			// Map short host aliases to canonical names so import / init /
			// install all speak the same vocabulary. "cursor", "files",
			// "github" are non-agent sources and stay as-is.
			source := from
			switch source {
			case "claude":
				source = "claude-code"
			case "codex":
				source = "codex-cli"
			case "gemini":
				source = "gemini-cli"
			case "open-code", "open_code":
				source = "opencode"
			case "copilot", "github-copilot", "github-copilot-cli":
				source = "copilot-cli"
			}
			if !folderImportHints["shmem import --from "+source] {
				if importDir != "" {
					return fmt.Errorf("--dir applies to agent history (claude-code, cursor, codex-cli, copilot-cli, cline, opencode), not %q", from)
				}
				// No session folder to check: in scoped mode the
				// import has to land in a project on the list.
				if source != "" && source != "snapshot" {
					if ghPerRepo && filter.scoped.Scoped {
						return fmt.Errorf("--per-repo isn't available in scoped mode: name a project on the list with --project")
					}
					if targetProject, err = scopedImportTarget(targetProject); err != nil {
						return err
					}
				}
			}
			switch source {
			case "claude-code":
				var since time.Time
				if sinceStr != "" {
					var err error
					since, err = parseTimeArg(sinceStr)
					if err != nil {
						return fmt.Errorf("invalid --since: %w", err)
					}
				}
				return runImportClaude(claudeProject, since, dryRun, targetProject)
			case "cursor":
				var since time.Time
				if sinceStr != "" {
					var err error
					since, err = parseTimeArg(sinceStr)
					if err != nil {
						return fmt.Errorf("invalid --since: %w", err)
					}
				}
				return runImportCursor(since, dryRun, targetProject)
			case "codex-cli":
				var since time.Time
				if sinceStr != "" {
					var err error
					since, err = parseTimeArg(sinceStr)
					if err != nil {
						return fmt.Errorf("invalid --since: %w", err)
					}
				}
				return runImportCodex(since, dryRun, targetProject)
			case "copilot-cli":
				var since time.Time
				if sinceStr != "" {
					var err error
					since, err = parseTimeArg(sinceStr)
					if err != nil {
						return fmt.Errorf("invalid --since: %w", err)
					}
				}
				return runImportCopilot(since, dryRun, targetProject)
			case "cline":
				var since time.Time
				if sinceStr != "" {
					var err error
					since, err = parseTimeArg(sinceStr)
					if err != nil {
						return fmt.Errorf("invalid --since: %w", err)
					}
				}
				return runImportCline(since, dryRun, targetProject)
			case "opencode":
				var since time.Time
				if sinceStr != "" {
					var err error
					since, err = parseTimeArg(sinceStr)
					if err != nil {
						return fmt.Errorf("invalid --since: %w", err)
					}
				}
				return runImportOpenCode(since, dryRun, targetProject)
			case "chatgpt":
				var since time.Time
				if sinceStr != "" {
					var err error
					since, err = parseTimeArg(sinceStr)
					if err != nil {
						return fmt.Errorf("invalid --since: %w", err)
					}
				}
				var zipPath string
				if len(args) > 1 {
					return fmt.Errorf("--from chatgpt accepts at most one positional path argument")
				}
				if len(args) == 1 {
					zipPath = args[0]
				}
				return runImportChatGPT(zipPath, since, dryRun, targetProject)
			case "agentgateway", "agw":
				var since time.Time
				if sinceStr != "" {
					var err error
					since, err = parseTimeArg(sinceStr)
					if err != nil {
						return fmt.Errorf("invalid --since: %w", err)
					}
				}
				return runImportAgentgateway(agwDB, since, agwLimit, dryRun, targetProject, agwIncludeSystem)
			case "files":
				return runImportFiles(args, includeExts, targetProject, dryRun)
			case "snapshot":
				return runImportSnapshot(args, targetProject, dryRun)
			case "muse":
				wm := museWatermarkPath
				if !cmd.Flags().Changed("muse-watermark") {
					wm = filepath.Join(museStateDir(), "watermark.json")
				}
				return runImportMuse(museImportOpts{paths: args, chatID: museChat, includeDeveloper: agwIncludeSystem, dryRun: dryRun, targetProject: targetProject, watermark: wm, midTurn: museMidTurn})
			case "github":
				return runImportGithub(ghRepos, ghOrg, sinceStr, dryRun, targetProject, ghPerRepo)
			case "":
				return fmt.Errorf("--from is required (supported: claude-code, cursor, codex-cli, copilot-cli, cline, opencode, chatgpt, files, snapshot, github, agentgateway, muse)")
			default:
				return fmt.Errorf("unsupported source %q (supported: claude-code, cursor, codex-cli, copilot-cli, cline, opencode, chatgpt, files, snapshot, github, agentgateway, muse)", from)
			}
		},
	}

	cmd.Flags().StringVar(&from, "from", "", "Source to import from (default: every agent's history for this folder: claude-code, cursor, codex-cli, copilot-cli, cline, opencode, chatgpt, files, github, or agentgateway)")
	cmd.Flags().BoolVar(&autoMode, "auto", false, "Run every detected importer (claude-code, cursor, codex-cli, copilot-cli, cline, opencode, chatgpt) with per-source defaults. Skips sources that need extra config (github needs --repo/--org; files needs paths).")
	cmd.Flags().StringVarP(&targetProject, "project", "p", "", "Target shmem project (default: current project via .shmem/project walk-up)")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "Show what would be imported without writing")

	// --from claude flags
	cmd.Flags().StringVar(&importDir, "dir", "", "Only sessions that ran in this folder, its subfolders or its git worktrees (--from claude-code, cursor, codex-cli, copilot-cli, cline, opencode, or --auto)")
	cmd.Flags().StringVar(&claudeProject, "claude-project", "", "Filter to a specific Claude project directory name (--from claude-code); --dir does this for every agent")
	cmd.Flags().StringVar(&sinceStr, "since", "", "Only import items after this time (--from claude-code, cursor, codex-cli, copilot-cli, cline, opencode, chatgpt, agentgateway, or github): "+timeArgHelp)

	// --from files flags
	cmd.Flags().StringVar(&includeExts, "include", ".md,.txt", "Comma-separated file extensions to include when walking directories (--from files)")

	// --from github flags
	cmd.Flags().StringVar(&agwDB, "db", "", "agentgateway request-log database path (--from agentgateway)")
	cmd.Flags().IntVar(&agwLimit, "limit", 0, "Stop after this many request-log rows, 0 for all (--from agentgateway)")
	cmd.Flags().BoolVar(&agwIncludeSystem, "include-system", false, "Import system-role messages too: agentgateway system prompts, which repeat on every call, or Muse developer items (job deliveries, handoffs, runtime notices). Off by default (--from agentgateway, muse)")
	cmd.Flags().StringVar(&museChat, "muse-chat", "", "Chat id for Muse items that carry no chat_id (--from muse)")
	cmd.Flags().BoolVar(&museMidTurn, "muse-mid-turn", false, "For a sync the Muse agent runs inside a turn: leave out the turn's own reply, which may be unfinished, for a later sync (--from muse)")
	cmd.Flags().StringVar(&museWatermarkPath, "muse-watermark", "", "Watermark file the import advances per chat; empty for none (--from muse; default "+config.RootLabel("muse", "watermark.json")+")")

	cmd.Flags().StringArrayVar(&ghRepos, "repo", nil, "Restrict import to repo(s) in OWNER/REPO form; can be repeated (--from github)")
	cmd.Flags().StringVar(&ghOrg, "org", "", "Restrict import to all repos in this organization (--from github)")
	cmd.Flags().BoolVar(&ghPerRepo, "per-repo", false, "Route each GitHub repo into its own shmem project named owner-repo (--from github)")

	return cmd
}

// sessionInfo describes a discovered Claude Code transcript file.
type sessionInfo struct {
	Path      string
	Project   string // project directory name
	SessionID string // derived from filename
}

func runImportClaude(claudeProject string, since time.Time, dryRun bool, targetProject string) error {
	// Discover sessions
	fmt.Fprintf(os.Stderr, "Scanning ~/.claude/projects/...\n")
	sessions, err := discoverClaudeSessions(claudeProject, since)
	if err != nil {
		// "Directory not found" isn't an error — it just means the user
		// hasn't used Claude Code on this machine, which is normal in a
		// fresh container or for users on other agents. Treat as
		// "nothing to import" so the manifest's source-detection step
		// (parallel dry-runs across sources) can read exit code 0
		// uniformly across all four sources.
		if errors.Is(err, fs.ErrNotExist) {
			fmt.Fprintf(os.Stderr, "No Claude Code transcripts found at ~/.claude/projects/. Nothing to import.\n")
			return nil
		}
		return fmt.Errorf("discover sessions: %w", err)
	}

	// Group sessions by Claude project (used for per-Claude-dir routing and
	// for human-readable per-project progress output).
	byProject := make(map[string][]sessionInfo)
	// listedProject is the scoped-mode project for a Claude project
	// directory, whose sessions all ran in one folder.
	listedProject := make(map[string]string)
	if importScope.active() {
		kept := sessions[:0]
		for _, s := range sessions {
			listed, ok := importScope.take(readCwdFromSession(s.Path))
			if !ok {
				continue
			}
			if listed != "" {
				listedProject[s.Project] = listed
			}
			kept = append(kept, s)
		}
		sessions = kept
	}
	for _, s := range sessions {
		byProject[s.Project] = append(byProject[s.Project], s)
	}
	fmt.Fprintf(os.Stderr, "Found %d sessions across %d projects\n", len(sessions), len(byProject))

	if len(sessions) == 0 {
		fmt.Fprintf(os.Stderr, "Nothing to import.\n")
		return nil
	}

	// Import each Claude project into its corresponding shmem project
	totalImported := 0
	totalDupes := 0
	totalSessions := 0
	// skippedEmptyProjects counts Claude projects whose sessions all parsed to
	// zero facts after the min-length / ignore filters. Surfaced in the
	// footer so the user can tell the header session count and footer
	// session count apart — otherwise "Found 20 sessions" vs.
	// "Done: ... from 19 sessions" looks like a bug.
	skippedEmptyProjects := 0
	skippedEmptySessions := 0
	// importedByProject tracks newly-imported fact counts per shmem project tag
	// (dupes excluded). Used by the post-import orientation hint to call out
	// what just got written.
	importedByProject := make(map[string]int)

	// Unified-memory model: open the unified DB once and carry one dedup
	// set across all Claude projects. Each fact gets tagged with its
	// source-project name (or the --project override), which becomes the
	// Project column in the unified DB.
	dbPath := projects.GetActiveDBPath()
	var memDB *db.MemoryDB
	var dedup *importDedup
	if !dryRun {
		var err error
		memDB, err = db.Open(dbPath, llm.NewMockLLM(), nil)
		if err != nil {
			return fmt.Errorf("open unified db: %w", err)
		}
		defer memDB.Close()
		dedup, err = loadImportDedup(memDB)
		if err != nil {
			return fmt.Errorf("dedup: %w", err)
		}
	} else {
		dedup = newImportDedup()
	}

	for claudeDir, projSessions := range byProject {
		// Destination project tag: --project override wins, otherwise derive
		// from the Claude project directory name.
		shmemProject := importProject(targetProject, listedProject[claudeDir], func() string {
			return claudeDirToProjectName(claudeDir, projSessions)
		})

		// Load .shmemignore for THIS project tag — different Claude
		// projects can have different sensitive-content rules.
		matcher, err := ignore.LoadForProjectTag(shmemProject)
		if err != nil {
			matcher = ignore.Builtin() // a broken file still gets the built-in rules
		}

		// Parse sessions for this project
		var facts []types.Fact
		var parseErrors int
		for _, sess := range projSessions {
			parsed, err := parseClaudeSession(sess.Path, sess.SessionID, matcher)
			if err != nil {
				parseErrors++
				continue
			}
			facts = append(facts, parsed...)
		}

		if parseErrors > 0 {
			fmt.Fprintf(os.Stderr, "  Warning: %d sessions in %s had parse errors\n", parseErrors, claudeDir)
		}

		if len(facts) == 0 {
			skippedEmptyProjects++
			skippedEmptySessions += len(projSessions)
			continue
		}

		// Stamp project tag on every fact (preserves any pre-existing tag).
		for i := range facts {
			if facts[i].Project == "" {
				facts[i].Project = shmemProject
			}
		}

		if dryRun {
			fmt.Fprintf(os.Stderr, "  %s -> project=%s: %d facts from %d sessions\n",
				claudeDir, shmemProject, len(facts), len(projSessions))
			totalImported += len(facts)
			totalSessions += len(projSessions)
			// Track destination shmem projects in dry-run too so the
			// footer's "into N projects" count is correct when --project
			// is overriding many source projects into one shmem project.
			importedByProject[shmemProject] += len(facts)
			continue
		}

		var unique []types.Fact
		dupeCount := 0
		for _, f := range facts {
			if dedup.seen(f) {
				dupeCount++
				continue
			}
			unique = append(unique, f)
		}

		if len(unique) > 0 {
			const batchSize = 5000
			for i := 0; i < len(unique); i += batchSize {
				end := i + batchSize
				if end > len(unique) {
					end = len(unique)
				}
				if _, err := memDB.InsertBatch(unique[i:end]); err != nil {
					return fmt.Errorf("batch insert (project=%s): %w", shmemProject, err)
				}
			}
		}

		fmt.Fprintf(os.Stderr, "  project=%s: %d imported, %d duplicates (%d sessions)\n",
			shmemProject, len(unique), dupeCount, len(projSessions))
		totalImported += len(unique)
		totalDupes += dupeCount
		totalSessions += len(projSessions)
		importedByProject[shmemProject] += len(unique)
	}

	// Save once at the end (single commit of accumulated index changes).
	if !dryRun && memDB != nil {
		if err := memDB.Save(); err != nil {
			return fmt.Errorf("save unified db: %w", err)
		}
	}

	// `into N projects` means the count of *destination shmem projects*.
	// When --project overrides, every Claude project routes into one shmem
	// project — len(importedByProject) is the right count, not len(byProject)
	// which would print the source side and confuse the user.
	importedProjects := len(importedByProject)
	if skippedEmptyProjects > 0 {
		fmt.Fprintf(os.Stderr, "  Note: skipped %d empty Claude %s (%d %s with no exportable turns).\n",
			skippedEmptyProjects, plural(skippedEmptyProjects, "project", "projects"),
			skippedEmptySessions, plural(skippedEmptySessions, "session", "sessions"))
	}

	if dryRun {
		fmt.Fprintf(os.Stderr, "Dry run: would import %d facts from %d %s into %d %s\n",
			totalImported,
			totalSessions, plural(totalSessions, "session", "sessions"),
			importedProjects, plural(importedProjects, "project", "projects"))
	} else {
		fmt.Fprintf(os.Stderr, "Done: %d facts imported, %d duplicates skipped from %d %s into %d %s (unified DB at %s)\n",
			totalImported, totalDupes,
			totalSessions, plural(totalSessions, "session", "sessions"),
			importedProjects, plural(importedProjects, "project", "projects"),
			dbPath)

		// Orient the user: their cwd may resolve to the `default` project (empty)
		// while all the newly-imported data lives in per-directory projects.
		// Source counts from the unified DB (Store.FactCountsByProject) rather
		// than the legacy projects.ListProjects() registry.
		counts, _ := memDB.Store.FactCountsByProject()
		printPostImportOrientation(os.Stderr, counts, importedByProject, projects.GetCurrentProject())
	}
	if totalImported > 0 {
		telemetry.Activation(telemetry.MilestoneImported)
	}
	return nil
}

// claudeDirToProjectName converts a Claude project directory name to a shmem project name.
// It reads the cwd from the first transcript entry to get the actual filesystem path,
// then uses filepath.Base() as the project name.
// e.g., cwd="/Users/me/repos/foo" -> "foo"
// For worktrees (shmem or git), resolves to the parent repo name.
// Falls back to "default" if the name can't be derived.
func claudeDirToProjectName(dirName string, sessions []sessionInfo) string {
	// Worktree convention: "..--claude-worktrees-<name>" means it belongs to the parent project.
	// Split on double-dash to get the base project dir.
	if idx := strings.Index(dirName, "--"); idx > 0 {
		dirName = dirName[:idx]
	}

	// Try to read the cwd from a session file to get the real filesystem path
	for _, sess := range sessions {
		if cwd := readCwdFromSession(sess.Path); cwd != "" {
			cwd = resolveRepoRoot(cwd)
			name := strings.ToLower(filepath.Base(cwd))
			if name != "" && projects.ValidateProjectName(name) == nil {
				return name
			}
		}
	}

	// Fallback: last component of the dir name (may be wrong for hyphenated names)
	parts := strings.Split(strings.TrimPrefix(dirName, "-"), "-")
	name := strings.ToLower(parts[len(parts)-1])
	if name != "" && projects.ValidateProjectName(name) == nil {
		return name
	}
	return "default"
}

// resolveRepoRoot resolves a directory path to its git repository root.
// This handles three cases:
//  1. shmem worktrees: /repo/.claude/worktrees/foo → /repo
//  2. git worktrees: .git is a file with "gitdir: /main-repo/.git/worktrees/foo" → /main-repo
//  3. normal repos: returned as-is
func resolveRepoRoot(dir string) string {
	// Case 1: shmem worktree paths
	if idx := strings.Index(dir, "/.claude/worktrees/"); idx > 0 {
		return dir[:idx]
	}

	// Case 2: git worktrees — .git is a file, not a directory
	gitPath := filepath.Join(dir, ".git")
	info, err := os.Lstat(gitPath)
	if err != nil || info.IsDir() {
		return dir // normal repo or no .git — return as-is
	}

	// .git is a file — read it to find the main repo
	data, err := os.ReadFile(gitPath)
	if err != nil {
		return dir
	}
	content := strings.TrimSpace(string(data))
	if !strings.HasPrefix(content, "gitdir: ") {
		return dir
	}

	// Parse gitdir path: typically "/path/to/main-repo/.git/worktrees/<name>"
	gitdir := strings.TrimPrefix(content, "gitdir: ")
	// Make absolute if relative
	if !filepath.IsAbs(gitdir) {
		gitdir = filepath.Join(dir, gitdir)
	}
	gitdir = filepath.Clean(gitdir)

	// Walk up from the gitdir to find the main repo root
	// Pattern: <repo>/.git/worktrees/<name> → <repo>
	if idx := strings.Index(gitdir, string(filepath.Separator)+".git"+string(filepath.Separator)); idx > 0 {
		return gitdir[:idx]
	}

	return dir
}

// readCwdFromSession reads the cwd field from the first entry in a transcript file.
func readCwdFromSession(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 10*1024*1024)
	for scanner.Scan() {
		var rec struct {
			CWD string `json:"cwd"`
		}
		if json.Unmarshal(scanner.Bytes(), &rec) == nil && rec.CWD != "" {
			return rec.CWD
		}
	}
	return ""
}

// discoverClaudeSessions scans ~/.claude/projects/ for JSONL transcript files.
func discoverClaudeSessions(claudeProject string, since time.Time) ([]sessionInfo, error) {
	baseDir := filepath.Join(claudeConfigDir(), "projects")

	var projectDirs []string
	if claudeProject != "" {
		dir := filepath.Join(baseDir, claudeProject)
		if info, err := os.Stat(dir); err == nil && info.IsDir() {
			projectDirs = []string{dir}
		} else {
			return nil, fmt.Errorf("Claude project directory not found: %s", dir)
		}
	} else {
		entries, err := os.ReadDir(baseDir)
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", baseDir, err)
		}
		for _, e := range entries {
			if e.IsDir() {
				projectDirs = append(projectDirs, filepath.Join(baseDir, e.Name()))
			}
		}
	}

	var sessions []sessionInfo
	for _, dir := range projectDirs {
		projectName := filepath.Base(dir)
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".jsonl") {
				continue
			}

			// Pre-filter by file modification time
			if !since.IsZero() {
				info, err := e.Info()
				if err != nil {
					continue
				}
				if info.ModTime().Before(since) {
					continue
				}
			}

			sessionID := strings.TrimSuffix(e.Name(), ".jsonl")
			sessions = append(sessions, sessionInfo{
				Path:      filepath.Join(dir, e.Name()),
				Project:   projectName,
				SessionID: sessionID,
			})
		}
	}

	return sessions, nil
}

// claudeRecord is a minimal representation of a Claude Code transcript entry.
// We use json.RawMessage for the message field to avoid parsing entries we skip.
type claudeRecord struct {
	Type      string          `json:"type"`
	Timestamp string          `json:"timestamp"`
	SessionID string          `json:"sessionId"`
	PromptID  string          `json:"promptId"`
	Message   json.RawMessage `json:"message"`
	// ToolUseResult is the harness's structured result on a tool_result
	// entry. Only an AskUserQuestion result is read from it.
	ToolUseResult json.RawMessage `json:"toolUseResult"`
}

// claudeMarkers are the provenance markers on a Claude Code user record.
// Recent Claude Code writes origin.kind ("human", "peer",
// "task-notification") and promptSource ("typed", "sdk", "queued",
// "system"); isMeta marks harness-written turns such as skill expansions
// and command caveats. Older transcripts carry none of them.
type claudeMarkers struct {
	IsMeta       bool   `json:"isMeta"`
	PromptSource string `json:"promptSource"`
	Origin       struct {
		Kind string `json:"kind"`
	} `json:"origin"`
}

// readClaudeMarkers decodes line's markers on their own, so a marker of an
// unexpected type costs only the classification, never the record.
func readClaudeMarkers(line []byte) claudeMarkers {
	var m claudeMarkers
	if json.Unmarshal(line, &m) != nil {
		return claudeMarkers{}
	}
	return m
}

// claudeUserTurn says who wrote a Claude Code user record and returns its
// text with harness blocks stripped. The transcript's origin.kind decides
// when present. Without it, an agent message is recognised by its framing
// first, so isMeta and promptSource only separate harness turns from the
// person's.
func claudeUserTurn(m claudeMarkers, content string) (injected.Kind, string) {
	kind, rest := classifyUserTurn(content)
	switch m.Origin.Kind {
	case "human":
		return injected.Human, rest
	case "task-notification":
		return injected.Harness, rest
	case "":
	default: // "peer" and any kind added later: not the person
		return injected.Agent, rest
	}
	if kind == injected.Agent {
		return kind, rest
	}
	if m.IsMeta || m.PromptSource == "system" {
		return injected.Harness, rest
	}
	return kind, rest
}

type claudeMessage struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

// parseClaudeSession reads a single JSONL transcript file and extracts facts.
func parseClaudeSession(path string, sessionID string, matcher *ignore.Matcher) ([]types.Fact, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var facts []types.Fact
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 10*1024*1024) // 10MB max line

	callerUser := os.Getenv("SHMEM_CALLER_USER")

	// Ids of the AskUserQuestion calls seen so far: the tool_result entry
	// answering one carries the user's pick.
	askIDs := map[string]bool{}

	for scanner.Scan() {
		var rec claudeRecord
		if json.Unmarshal(scanner.Bytes(), &rec) != nil {
			continue
		}

		ts := parseTimestamp(rec.Timestamp)

		switch rec.Type {
		case "user":
			if f, ok := askUserQuestionFact(rec, askIDs, sessionID, ts, callerUser, matcher); ok {
				facts = append(facts, f)
				continue
			}
			content := extractUserContent(rec.Message)
			if content == "" {
				continue
			}
			// A turn the harness injected is not the user's words: drop
			// notifications and harness framing, keep agent messages as llm.
			origin, content := claudeUserTurn(readClaudeMarkers(scanner.Bytes()), content)
			if origin == injected.Harness {
				continue
			}
			source := types.SourceUser
			meta := map[string]string{"imported_from": "claude", "session_id": sessionID}
			if origin == injected.Agent {
				source = types.SourceLLM
				meta["origin"] = origin.String()
			}
			if len(strings.TrimSpace(content)) < 10 {
				continue
			}
			// Apply .shmemignore
			if matcher != nil {
				content, err = matcher.Apply(content)
				if err != nil || strings.TrimSpace(content) == "" {
					continue
				}
			}
			facts = append(facts, types.Fact{
				ID:          types.NewFactID(),
				Content:     strings.TrimSpace(content),
				Source:      source,
				Timestamp:   ts,
				CallerUser:  callerUser,
				CallerAgent: "claude-code",
				Metadata:    meta,
			})

		case "assistant":
			for _, id := range toolUseIDs(rec.Message, askUserQuestionTool) {
				askIDs[id] = true
			}
			textFacts, toolFacts := extractAssistantContent(rec.Message, sessionID, ts, callerUser, matcher)
			facts = append(facts, textFacts...)
			facts = append(facts, toolFacts...)
		}
		// Skip: system, file-history-snapshot, queue-operation, etc.
	}

	return facts, scanner.Err()
}

// extractUserContent extracts text from a user message.
// message.content can be a string or an array of content blocks.
func extractUserContent(rawMsg json.RawMessage) string {
	if len(rawMsg) == 0 {
		return ""
	}

	var msg claudeMessage
	if json.Unmarshal(rawMsg, &msg) != nil {
		return ""
	}

	// Try string content first
	var strContent string
	if json.Unmarshal(msg.Content, &strContent) == nil {
		return strings.TrimSpace(strContent)
	}

	// Try array of content blocks
	var blocks []contentBlock
	if json.Unmarshal(msg.Content, &blocks) != nil {
		return ""
	}

	var parts []string
	for _, b := range blocks {
		if b.Type == "text" && strings.TrimSpace(b.Text) != "" {
			parts = append(parts, strings.TrimSpace(b.Text))
		}
		// Skip tool_result blocks — those are API-level tool results, not user prompts
	}
	return strings.Join(parts, "\n")
}

// extractAssistantContent extracts text and tool-use facts from an assistant message.
func extractAssistantContent(rawMsg json.RawMessage, sessionID string, ts time.Time, callerUser string, matcher *ignore.Matcher) (textFacts, toolFacts []types.Fact) {
	if len(rawMsg) == 0 {
		return
	}

	var msg claudeMessage
	if json.Unmarshal(rawMsg, &msg) != nil {
		return
	}

	var blocks []contentBlock
	if json.Unmarshal(msg.Content, &blocks) != nil {
		return
	}

	meta := map[string]string{"imported_from": "claude", "session_id": sessionID}

	var textParts []string
	for _, b := range blocks {
		switch b.Type {
		case "text":
			if t := strings.TrimSpace(b.Text); t != "" {
				textParts = append(textParts, t)
			}
		case "tool_use":
			line := formatToolUse(b.Name, b.Input)
			if len(line) >= 20 {
				if matcher != nil {
					filtered, err := matcher.Apply(line)
					if err != nil || strings.TrimSpace(filtered) == "" {
						continue
					}
					line = filtered
				}
				toolFacts = append(toolFacts, types.Fact{
					ID:          types.NewFactID(),
					Content:     line,
					Source:      types.SourceTool,
					Timestamp:   ts,
					CallerUser:  callerUser,
					CallerAgent: "claude-code",
					Metadata:    meta,
				})
			}
		}
		// Skip "thinking" blocks
	}

	if len(textParts) > 0 {
		text := strings.Join(textParts, "\n")
		if len(text) >= 20 {
			if matcher != nil {
				filtered, err := matcher.Apply(text)
				if err != nil || strings.TrimSpace(filtered) == "" {
					return
				}
				text = filtered
			}
			textFacts = append(textFacts, types.Fact{
				ID:          types.NewFactID(),
				Content:     text,
				Source:      types.SourceLLM,
				Timestamp:   ts,
				CallerUser:  callerUser,
				CallerAgent: "claude-code",
				Metadata:    meta,
			})
		}
	}

	return
}

// dedupHash computes a fast hash of content + timestamp for deduplication.
func dedupHash(content string, ts time.Time) uint64 {
	h := fnv.New64a()
	h.Write([]byte(content))
	h.Write([]byte(ts.Format(time.RFC3339Nano)))
	return h.Sum64()
}

// parseTimestamp parses an ISO 8601 timestamp from a Claude transcript.
func parseTimestamp(s string) time.Time {
	// Try RFC3339Nano first (has fractional seconds)
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t
	}
	// Try RFC3339
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t
	}
	// Fallback: try common variations
	if t, err := time.Parse("2006-01-02T15:04:05.000Z", s); err == nil {
		return t
	}
	return time.Now()
}

// --- Files import ---

// runImportFiles ingests local files / directories into a shmem project. Used
// to backfill notes, documentation, conversation logs, etc. into memory.
//
// Inputs:
//   - args: positional file or directory paths. If empty, paths are read
//     newline-separated from stdin (xargs/find friendly).
//   - includeSpec: comma-separated extensions like ".md,.txt" — applied to
//     directory walks; explicitly-named files are always ingested.
//   - targetProject: shmem project name. Empty → resolve via .shmem/project
//     walk-up, then default.
//   - dryRun: report what would be imported without writing.
func runImportFiles(args []string, includeSpec string, targetProject string, dryRun bool) error {
	includeExts := parseIncludeSpec(includeSpec)

	// Collect input paths: positional args or stdin (newline-separated)
	inputs := args
	if len(inputs) == 0 {
		stdinPaths, err := readPathsFromStdin()
		if err != nil {
			return fmt.Errorf("read stdin: %w", err)
		}
		inputs = stdinPaths
	}
	if len(inputs) == 0 {
		return fmt.Errorf("no input files. Provide paths as arguments, or pipe newline-separated paths to stdin.")
	}

	// Expand inputs into a flat list of file paths.
	var filePaths, skipped []string
	for _, in := range inputs {
		expanded, skips, err := expandInputPath(in, includeExts)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Warning: %s: %v\n", in, err)
			continue
		}
		filePaths = append(filePaths, expanded...)
		skipped = append(skipped, skips...)
	}
	if len(skipped) > 0 {
		fmt.Fprintf(os.Stderr, "Skipped %d symlinked file(s) that point outside the folder being imported (name the target to import one):\n", len(skipped))
		for i, s := range skipped {
			if i == 10 {
				fmt.Fprintf(os.Stderr, "  ... and %d more\n", len(skipped)-10)
				break
			}
			fmt.Fprintf(os.Stderr, "  %s\n", s)
		}
	}
	if len(filePaths) == 0 {
		if len(skipped) > 0 {
			return fmt.Errorf("no files to import: %d matched, but all are symlinks leading outside the folder (see above)", len(skipped))
		}
		return fmt.Errorf("no files matched (extensions filter: %s)", strings.Join(includeExts, ","))
	}

	// Build facts from files.
	var facts []types.Fact
	for _, p := range filePaths {
		fileFacts, err := factsFromFile(p)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Warning: read %s: %v\n", p, err)
			continue
		}
		facts = append(facts, fileFacts...)
	}
	if len(facts) == 0 {
		fmt.Fprintf(os.Stderr, "Nothing to import (scanned %d files, found 0 paragraphs ≥10 chars).\n", len(filePaths))
		return nil
	}

	// Unified-memory model: writes target the unified DB; the project tag
	// is the --project override or the cwd-resolved project name.
	shmemProject := targetProject
	if shmemProject == "" {
		shmemProject = projects.ResolveProjectTag()
	}

	sink, dbPath, err := openUnifiedImportSink(dryRun)
	if err != nil {
		return err
	}
	defer sink.Close()

	// .shmemignore for the destination project tag (everything in
	// `shmem import --from files` lands under one tag).
	matcher, err := ignore.LoadForProjectTag(shmemProject)
	if err != nil {
		matcher = ignore.Builtin() // a broken file still gets the built-in rules
	}
	filtered := make([]types.Fact, 0, len(facts))
	for _, f := range facts {
		out, err := matcher.Apply(f.Content)
		if err != nil {
			continue
		}
		if strings.TrimSpace(out) == "" {
			continue
		}
		f.Content = out
		filtered = append(filtered, f)
	}

	if dryRun {
		fmt.Fprintf(os.Stderr, "Dry run: would import %d facts from %d %s into project %q (unified DB at %s)\n",
			len(filtered),
			len(filePaths), plural(len(filePaths), "file", "files"),
			shmemProject, dbPath)
		return nil
	}

	imported, dupes, err := sink.AddBatch(shmemProject, filtered, false)
	if err != nil {
		return err
	}

	fmt.Fprintf(os.Stderr, "Done: %d facts imported, %d duplicates skipped from %d %s into project %q\n",
		imported, dupes,
		len(filePaths), plural(len(filePaths), "file", "files"),
		shmemProject)

	// Parity with the per-agent importers: orient the user to what they
	// just wrote into. Only meaningful when something new actually landed
	// — the orientation helper itself no-ops on empty `imported`.
	importedByProject := map[string]int{}
	if imported > 0 {
		importedByProject[shmemProject] = imported
	}
	printPostImportOrientation(os.Stderr, sink.Counts(), importedByProject, projects.GetCurrentProject())
	if imported > 0 {
		telemetry.Activation(telemetry.MilestoneImported)
	}
	return nil
}

// parseIncludeSpec turns ".md,.txt" into [".md", ".txt"], trimming whitespace
// and ensuring each entry begins with a leading dot.
func parseIncludeSpec(spec string) []string {
	parts := strings.Split(spec, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if !strings.HasPrefix(p, ".") {
			p = "." + p
		}
		out = append(out, strings.ToLower(p))
	}
	return out
}

// readPathsFromStdin reads newline-separated paths from stdin until EOF.
// Empty lines are skipped; whitespace is trimmed.
func readPathsFromStdin() ([]string, error) {
	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 0, 64*1024), 10*1024*1024)
	var out []string
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		out = append(out, line)
	}
	return out, scanner.Err()
}

// expandInputPath turns an input path into one or more concrete file
// paths. A regular file is returned as-is regardless of extension (it
// was named explicitly). A directory is walked recursively and filtered
// by includeExts. skipped lists symlinked files left out.
//
// A directory to import is often someone else's (a cloned repo), and
// paths arrive from find via stdin or xargs as often as typed, so links
// are untrusted wherever they come from: git stores them, and one can
// point at ~/.aws/credentials or /dev/zero. A link inside a walked
// directory is followed only to a target inside that directory (a stow-
// or sync-linked notes folder); a symlinked file named directly is
// skipped, with its target to name instead. A symlinked directory named
// directly is walked at its target, which then bounds its links.
func expandInputPath(input string, includeExts []string) (paths, skipped []string, err error) {
	li, err := os.Lstat(input)
	if err != nil {
		return nil, nil, err
	}
	root := input
	if li.Mode()&os.ModeSymlink != 0 {
		target, err := filepath.EvalSymlinks(input)
		if err != nil {
			return nil, nil, err
		}
		ti, err := os.Stat(target)
		if err != nil {
			return nil, nil, err
		}
		if !ti.IsDir() {
			return nil, []string{input + " -> " + target}, nil
		}
		root = target
	} else if !li.IsDir() {
		return []string{input}, nil, nil
	}
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return nil, nil, err
	}

	err = filepath.Walk(root, func(path string, fi os.FileInfo, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if fi.IsDir() {
			return nil
		}
		ext := strings.ToLower(filepath.Ext(path))
		wanted := false
		for _, want := range includeExts {
			if ext == want {
				wanted = true
				break
			}
		}
		if !wanted {
			return nil
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			target, err := filepath.EvalSymlinks(path)
			if err != nil || !within(realRoot, target) {
				skipped = append(skipped, path+" -> "+target)
				return nil
			}
			ti, err := os.Stat(target)
			if err != nil || !ti.Mode().IsRegular() {
				skipped = append(skipped, path+" -> "+target)
				return nil
			}
			paths = append(paths, path)
			return nil
		}
		if fi.Mode().IsRegular() {
			paths = append(paths, path)
		}
		return nil
	})
	return paths, skipped, err
}

// within reports whether path is dir or inside it (both resolved).
func within(dir, path string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// maxImportFileBytes bounds one file imported as notes.
const maxImportFileBytes = 64 << 20

// factsFromFile reads a file and converts it into one fact per paragraph.
// Each fact's content is prefixed with the file title (base name without
// extension) and, for markdown files, the heading path the paragraph sits
// under — e.g. "[Brian LeVee: Current Focus] …". Without the prefix,
// entities that appear only in the filename or a heading are invisible to
// retrieval. Paragraphs shorter than 10 characters are skipped. Timestamps
// come from the file's mtime so re-importing the same file dedups
// correctly (the dedup key is content+timestamp).
func factsFromFile(path string) ([]types.Fact, error) {
	data, err := readRegularFile(path, maxImportFileBytes)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	mtime := info.ModTime()
	ext := strings.ToLower(filepath.Ext(path))
	title := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	markdown := ext == ".md" || ext == ".markdown"
	paragraphs := splitFileParagraphs(string(data), markdown)
	facts := make([]types.Fact, 0, len(paragraphs))
	for _, para := range paragraphs {
		if len(para.text) < 10 {
			continue
		}
		prefix := "[" + title
		metadata := map[string]string{"source_file": path}
		if len(para.headings) > 0 {
			section := strings.Join(para.headings, " > ")
			prefix += ": " + section
			metadata["section"] = section
		}
		facts = append(facts, types.Fact{
			ID:        types.NewFactID(),
			Content:   prefix + "] " + para.text,
			Source:    types.SourceTool,
			Timestamp: mtime,
			Metadata:  metadata,
		})
	}
	return facts, nil
}

// fileParagraph is a blank-line-delimited paragraph together with the
// markdown heading path (outermost first) it sits under.
type fileParagraph struct {
	headings []string
	text     string
}

// splitFileParagraphs splits text on blank-line boundaries, joining
// consecutive non-empty lines with a single space. When markdown is true,
// ATX heading lines (#, ##, …) are not emitted as paragraphs; instead they
// set the heading path attached to the paragraphs that follow them.
func splitFileParagraphs(text string, markdown bool) []fileParagraph {
	type headingFrame struct {
		level int
		text  string
	}
	var paragraphs []fileParagraph
	var current strings.Builder
	var stack []headingFrame
	flush := func() {
		if current.Len() == 0 {
			return
		}
		var headings []string
		for _, f := range stack {
			headings = append(headings, f.text)
		}
		paragraphs = append(paragraphs, fileParagraph{headings: headings, text: current.String()})
		current.Reset()
	}
	for _, line := range strings.Split(text, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			flush()
			continue
		}
		if markdown {
			if level, heading, ok := parseATXHeading(trimmed); ok {
				flush()
				for len(stack) > 0 && stack[len(stack)-1].level >= level {
					stack = stack[:len(stack)-1]
				}
				stack = append(stack, headingFrame{level: level, text: heading})
				continue
			}
		}
		if current.Len() > 0 {
			current.WriteByte(' ')
		}
		current.WriteString(trimmed)
	}
	flush()
	return paragraphs
}

// parseATXHeading parses a markdown ATX heading line ("## Title", with an
// optional closing hash sequence like "## Title ##"). The line must
// already be whitespace-trimmed.
func parseATXHeading(line string) (level int, text string, ok bool) {
	i := 0
	for i < len(line) && line[i] == '#' {
		i++
	}
	if i == 0 || i > 6 || i >= len(line) || (line[i] != ' ' && line[i] != '\t') {
		return 0, "", false
	}
	text = strings.TrimSpace(line[i:])
	// A closing hash sequence only counts if separated from the text by a
	// space ("## C#" keeps its hash, "## Title ##" drops it).
	if stripped := strings.TrimRight(text, "#"); stripped != text && strings.HasSuffix(stripped, " ") {
		text = strings.TrimSpace(stripped)
	}
	if text == "" {
		return 0, "", false
	}
	return i, text, true
}

// insertFactsWithDedup opens the DB at dbPath, builds a content-hash dedup
// set from existing facts, and batch-inserts only new facts. Returns the
// imported and duplicate counts.
func insertFactsWithDedup(dbPath string, facts []types.Fact) (imported, dupes int, err error) {
	memDB, err := db.Open(dbPath, llm.NewMockLLM(), nil)
	if err != nil {
		return 0, 0, fmt.Errorf("open %s: %w", dbPath, err)
	}
	defer memDB.Close()

	dedup, err := loadImportDedup(memDB)
	if err != nil {
		return 0, 0, fmt.Errorf("dedup: %w", err)
	}

	unique := make([]types.Fact, 0, len(facts))
	for _, f := range facts {
		if dedup.seen(f) {
			dupes++
			continue
		}
		unique = append(unique, f)
	}

	if len(unique) == 0 {
		return 0, dupes, nil
	}

	const batchSize = 5000
	for i := 0; i < len(unique); i += batchSize {
		end := i + batchSize
		if end > len(unique) {
			end = len(unique)
		}
		if _, err := memDB.InsertBatch(unique[i:end]); err != nil {
			return 0, dupes, fmt.Errorf("batch insert: %w", err)
		}
	}
	if err := memDB.Save(); err != nil {
		return 0, dupes, fmt.Errorf("save: %w", err)
	}
	return len(unique), dupes, nil
}
