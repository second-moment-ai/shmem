package cli

import (
	"database/sql"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	_ "github.com/second-moment-ai/shmem/internal/sqlitedrv"
)

// importProbe is one source we can detect locally. Each probe returns
// whether the source is available and, where cheap, a count summary
// (e.g. "69 sessions"). The hint is the exact CLI invocation to run.
type importProbe struct {
	// label appears verbatim in the user-facing list. Keep it short
	// and concrete — "Claude Code sessions" not "Claude data".
	label string
	// summary is a human-readable quantity if cheaply available
	// ("69 sessions"). Empty string is fine when counting would
	// cost a directory walk we don't want at init time.
	summary string
	// hint is the exact command the user runs to act on the find.
	hint string
}

// probeImportSources runs all detectors and returns the ones that
// found something. Empty list means "nothing on disk worth offering";
// callers should suppress the whole block in that case.
//
// Every probe is bounded: bounded stats, capped directory reads, no
// network. The init flow must stay sub-second.
func probeImportSources() []importProbe {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	var out []importProbe
	if p := probeClaudeCode(claudeConfigDir()); p != nil {
		out = append(out, *p)
	}
	if p := probeCursor(home); p != nil {
		out = append(out, *p)
	}
	if p := probeCodex(home); p != nil {
		out = append(out, *p)
	}
	if p := probeCopilot(); p != nil {
		out = append(out, *p)
	}
	if p := probeCline(home); p != nil {
		out = append(out, *p)
	}
	if p := probeOpenCode(home); p != nil {
		out = append(out, *p)
	}
	if p := probeChatGPT(home); p != nil {
		out = append(out, *p)
	}
	if p := probeGitHub(); p != nil {
		out = append(out, *p)
	}
	return out
}

// probeClaudeCode looks for <claude config dir>/projects/<project>/*.jsonl
// transcripts and reports the total session count across projects.
func probeClaudeCode(claudeDir string) *importProbe {
	root := filepath.Join(claudeDir, "projects")
	matches, err := filepath.Glob(filepath.Join(root, "*", "*.jsonl"))
	if err != nil || len(matches) == 0 {
		return nil
	}
	return &importProbe{
		label:   "Claude Code sessions",
		summary: fmtCount(len(matches), "session"),
		hint:    "shmem import --from claude-code",
	}
}

// probeCursor looks for the Cursor SQLite stores. The presence of
// either globalStorage/state.vscdb or any workspaceStorage entry is
// enough to offer; we don't enumerate workspaces (cheap; small;
// stable). Linux/Windows paths can land in a follow-up.
func probeCursor(home string) *importProbe {
	root := filepath.Join(home, "Library", "Application Support", "Cursor", "User")
	if _, err := os.Stat(filepath.Join(root, "globalStorage", "state.vscdb")); err == nil {
		// Count workspaces if cheap — directory listing is O(1) syscall + per-entry stat.
		count := countSubdirs(filepath.Join(root, "workspaceStorage"), 1000)
		summary := "workspace history"
		if count > 0 {
			summary = fmtCount(count, "workspace")
		}
		return &importProbe{
			label:   "Cursor chats",
			summary: summary,
			hint:    "shmem import --from cursor",
		}
	}
	return nil
}

// probeCodex looks under $CODEX_HOME/sessions or ~/.codex/sessions
// and counts rollout-*.jsonl files within the YYYY/MM/DD nesting.
func probeCodex(home string) *importProbe {
	root := strings.TrimSpace(os.Getenv("CODEX_HOME"))
	if root == "" {
		root = filepath.Join(home, ".codex")
	}
	sessions := filepath.Join(root, "sessions")
	// Two levels of glob: YYYY/MM/DD/rollout-*.jsonl. We cap the
	// total match count by stopping after a reasonable upper bound
	// (the offer is the same whether the user has 5 or 500).
	matches, err := filepath.Glob(filepath.Join(sessions, "*", "*", "*", "rollout-*.jsonl"))
	if err != nil || len(matches) == 0 {
		return nil
	}
	return &importProbe{
		label:   "Codex CLI rollouts",
		summary: fmtCount(len(matches), "rollout"),
		hint:    "shmem import --from codex-cli",
	}
}

// probeCopilot counts Copilot CLI's saved sessions.
func probeCopilot() *importProbe {
	n := len(copilotSessionFiles())
	if n == 0 {
		return nil
	}
	return &importProbe{
		label:   "Copilot CLI sessions",
		summary: fmtCount(n, "session"),
		hint:    "shmem import --from copilot-cli",
	}
}

// probeCline checks both the CLI variant (~/.cline/data/sessions/)
// and the VS Code extension variant (saoudrizwan.claude-dev). Returns
// the first one found — we offer a single hint that covers either via
// the existing `shmem import --from cline` dispatch.
//
// Honors the same per-variant test overrides import_cline.go does, so the
// audit-time behavior matches what the importer will see when actually
// invoked. Each variant reads ITS OWN variable: this previously read
// SHMEM_CLINE_ROOT for the CLI root while import_cline.go treated that name
// as an alias for the VS CODE root, so setting it made the probe count the
// wrong tree and report a session count the importer would never produce.
func probeCline(home string) *importProbe {
	// CLI variant first — explicitly overridable.
	cliRoot := strings.TrimSpace(os.Getenv("SHMEM_TEST_CLINE_CLI_ROOT"))
	if cliRoot == "" {
		cliRoot = filepath.Join(home, ".cline", "data", "sessions")
	}
	if n := countSubdirs(cliRoot, 1000); n > 0 {
		return &importProbe{
			label:   "Cline sessions",
			summary: fmtCount(n, "session"),
			hint:    "shmem import --from cline",
		}
	}
	// VS Code extension variant.
	vscRoot := strings.TrimSpace(os.Getenv("SHMEM_TEST_CLINE_VSCODE_ROOT"))
	if vscRoot == "" {
		vscRoot = filepath.Join(home, "Library", "Application Support", "Code", "User",
			"globalStorage", "saoudrizwan.claude-dev", "tasks")
	}
	if n := countSubdirs(vscRoot, 1000); n > 0 {
		return &importProbe{
			label:   "Cline tasks (VS Code)",
			summary: fmtCount(n, "task"),
			hint:    "shmem import --from cline",
		}
	}
	return nil
}

// probeOpenCode checks for the OpenCode SQLite database at the XDG data dir
// (or ~/.local/share fallback). Returns nil when OpenCode has never been run.
func probeOpenCode(home string) *importProbe {
	base := strings.TrimSpace(os.Getenv("XDG_DATA_HOME"))
	if base == "" {
		base = filepath.Join(home, ".local", "share")
	}
	dbPath := filepath.Join(base, "opencode", "opencode.db")
	if _, err := os.Stat(dbPath); err != nil {
		return nil
	}
	// Count sessions with a cheap SELECT COUNT(*).
	dsn := "file:" + dbPath + "?mode=ro&immutable=1"
	conn, err := sql.Open("sqlite", dsn)
	if err != nil {
		return &importProbe{
			label: "OpenCode sessions",
			hint:  "shmem import --from opencode",
		}
	}
	defer conn.Close()
	count, err := openCodeSessionCount(conn)
	if err != nil {
		// A layout the importer can't read: offer the import anyway, so it
		// runs and says why instead of the history looking absent.
		return &importProbe{
			label: "OpenCode sessions",
			hint:  "shmem import --from opencode",
		}
	}
	if count == 0 {
		return nil
	}
	return &importProbe{
		label:   "OpenCode sessions",
		summary: fmtCount(count, "session"),
		hint:    "shmem import --from opencode",
	}
}

// probeChatGPT looks under ~/Downloads/ for a ChatGPT export zip. OpenAI
// has shipped two naming conventions historically; we accept either:
//
//   - chat-data*.zip          (older convention; documented in many tutorials)
//   - data-*-batch-*.zip      (current convention as of mid-2026)
//
// We don't validate the zip contents here — that's a real file read which
// would slow init. The importer itself confirms `conversations.json` exists
// and produces a clear error if the user picked the wrong zip.
func probeChatGPT(home string) *importProbe {
	downloads := filepath.Join(home, "Downloads")
	patterns := []string{
		filepath.Join(downloads, "chat-data*.zip"),
		filepath.Join(downloads, "data-*-batch-*.zip"),
	}
	seen := make(map[string]struct{})
	for _, p := range patterns {
		ms, _ := filepath.Glob(p)
		for _, m := range ms {
			seen[m] = struct{}{}
		}
	}
	if len(seen) == 0 {
		return nil
	}
	return &importProbe{
		label:   "ChatGPT export",
		summary: fmtCount(len(seen), "zip"),
		hint:    "shmem import --from chatgpt",
	}
}

// probeGitHub checks for an authenticated gh CLI. We don't enumerate
// PRs/issues — that's a network call. Just "you can pull your GitHub
// activity if you want" if the prerequisite is met.
func probeGitHub() *importProbe {
	if _, err := exec.LookPath("gh"); err != nil {
		return nil
	}
	// `gh auth status` exits 0 when authenticated. We swallow stderr;
	// the only signal we need is the exit code. Short timeout via
	// context isn't necessary — `gh auth status` is local.
	cmd := exec.Command("gh", "auth", "status")
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	if err := cmd.Run(); err != nil {
		return nil
	}
	return &importProbe{
		label:   "GitHub PRs/issues",
		summary: "gh authenticated",
		hint:    "shmem import --from github",
	}
}

// countSubdirs returns the number of immediate subdirectories of dir,
// up to cap. Returns 0 if dir does not exist or is not a directory.
// We use this as a cheap "is there anything here" probe — exact count
// is informative but not load-bearing.
func countSubdirs(dir string, cap int) int {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0
	}
	n := 0
	for _, e := range entries {
		if e.IsDir() {
			n++
			if n >= cap {
				break
			}
		}
	}
	return n
}

// fmtCount returns "N noun" or "N nouns" depending on cardinality.
// "1 session" / "69 sessions".
func fmtCount(n int, noun string) string {
	if n == 1 {
		return fmt.Sprintf("%d %s", n, noun)
	}
	return fmt.Sprintf("%d %ss", n, noun)
}

// importerFn is the per-source runner signature for runAllImports's
// dispatch. Wrapping the real runImportX functions as zero-arg
// closures keeps the dispatch table simple and lets tests verify the
// hint→runner mapping without invoking the real importers (which
// would write to the user's actual DB).
type importerFn func() error

// importersByHint maps each probe.hint to the importer that should
// run when the user accepts the offer. Keys are the literal command
// strings printed in the offer block, so the mapping is "what the
// user could have typed by hand."
//
// Sources that need extra flags (github needs --repo or --org;
// files needs path args) are intentionally absent — `runAllImports`
// falls through to a per-source manual hint for those.
var importersByHint = map[string]importerFn{
	"shmem import --from claude-code": func() error {
		return runImportClaude("", autoImport.since, autoImport.dryRun, autoImport.project)
	},
	"shmem import --from cursor": func() error {
		return runImportCursor(autoImport.since, autoImport.dryRun, autoImport.project)
	},
	"shmem import --from codex-cli": func() error {
		return runImportCodex(autoImport.since, autoImport.dryRun, autoImport.project)
	},
	"shmem import --from copilot-cli": func() error {
		return runImportCopilot(autoImport.since, autoImport.dryRun, autoImport.project)
	},
	"shmem import --from cline": func() error {
		return runImportCline(autoImport.since, autoImport.dryRun, autoImport.project)
	},
	"shmem import --from opencode": func() error {
		return runImportOpenCode(autoImport.since, autoImport.dryRun, autoImport.project)
	},
	"shmem import --from chatgpt": func() error {
		return runImportChatGPT("", autoImport.since, autoImport.dryRun, autoImport.project)
	},
}

// autoImport is what `shmem import --auto` (or a bare --dir) was asked
// for across every source it runs: --since, --dry-run and --project.
// The zero value, which install and a later agent's connection run
// with, imports everything for real under each source's own project.
var autoImport struct {
	since   time.Time
	dryRun  bool
	project string
}

// runAllImports runs every importer the probes detected, in sequence,
// with per-source-default routing. Default routing means:
//   - claude-code: one shmem project per Claude project
//   - cursor: one shmem project per workspace
//   - codex-cli: one shmem project per cwd
//   - copilot-cli: one shmem project per cwd
//   - cline: one shmem project per detected workspace
//
// Errors from one source are surfaced but do not abort the others —
// partial success is the right outcome for "run all imports" because
// each source is independent. The first error is returned for the
// caller's exit code; later errors are printed inline.
func runAllImports(probes []importProbe, w io.Writer) error {
	var firstErr error
	for _, p := range probes {
		fn, ok := importersByHint[p.hint]
		if !ok {
			// github / future sources that need explicit args.
			fmt.Fprintf(w, "\n=== %s ===\n", p.label)
			fmt.Fprintf(w, "Needs explicit config; run manually:\n  %s\n", p.hint)
			continue
		}
		if importScope.active() && !folderImportHints[p.hint] {
			// Nothing in this source says which folder it belongs to.
			fmt.Fprintf(w, "\n=== %s ===\n", p.label)
			fmt.Fprintf(w, "Not tied to a folder; to import it into a project, run:\n  %s --project <name>\n", p.hint)
			continue
		}
		fmt.Fprintf(w, "\n=== %s ===\n", p.label)
		if err := fn(); err != nil {
			fmt.Fprintf(w, "  error: %v\n", err)
			if firstErr == nil {
				firstErr = err
			}
		}
	}
	return firstErr
}
