package cli

import (
	"bufio"
	"database/sql"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/mattn/go-isatty"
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
	var count int
	if err := conn.QueryRow("SELECT COUNT(*) FROM session").Scan(&count); err != nil || count == 0 {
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

// printImportOffer writes the import-suggestion block to w. Does
// nothing (prints no header, no whitespace) if probes is empty —
// callers can call this unconditionally without ugly blank blocks.
//
// Format:
//
//	Found existing agent history you can import now:
//	  • Claude Code sessions   (69 sessions)   → shmem import --from claude-code
//	  • Cursor chats           (workspace history) → shmem import --from cursor
//	  ...
//
// This is intentionally a one-block readout, not interactive. The
// "should we offer to run it for you" interactive prompt is a
// follow-up — keeping this PR minimal and easy to revert.
func printImportOffer(w io.Writer, probes []importProbe) {
	if len(probes) == 0 {
		return
	}
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Found existing agent history you can import now:")
	// Compute a label width for column alignment so the arrows line
	// up. Don't bother with summary-column alignment — the hint is
	// the load-bearing column.
	maxLabel := 0
	for _, p := range probes {
		if len(p.label) > maxLabel {
			maxLabel = len(p.label)
		}
	}
	for _, p := range probes {
		pad := strings.Repeat(" ", maxLabel-len(p.label))
		if p.summary != "" {
			fmt.Fprintf(w, "  • %s%s  (%s)  → %s\n", p.label, pad, p.summary, p.hint)
		} else {
			fmt.Fprintf(w, "  • %s%s  → %s\n", p.label, pad, p.hint)
		}
	}
	// `--auto` only runs the sources that have an entry in
	// importersByHint. Anything else (github, which needs --repo/--org/
	// --since to be meaningful) falls through runAllImports's default
	// branch and is merely printed as a manual step. Saying "run them
	// all" without that caveat is a promise we don't keep, so name the
	// exceptions here instead of surprising the user afterwards.
	if manual := manualOnlyLabels(probes); len(manual) > 0 {
		// When *everything* detected is manual-only there is no "rest"
		// for --auto to run, so offering it at all is the same broken
		// promise in a smaller form. Reachable in practice: `gh` is
		// authenticated but no Claude/Codex/Cursor history exists on
		// disk, which is an ordinary fresh machine.
		if len(manual) == len(probes) {
			fmt.Fprintln(w, "\nEach of these needs its own flags — run the commands above individually.")
			return
		}
		fmt.Fprintf(w, "\nOr run the rest in one step: shmem import --auto\n")
		fmt.Fprintf(w, "  (%s needs its own flags — run it separately, as listed above.)\n",
			strings.Join(manual, " and "))
		return
	}
	fmt.Fprintln(w, "\nOr run them all: shmem import --auto")
}

// manualOnlyLabels returns the labels of probes that `--auto` will not
// actually import because they have no importersByHint entry. Keeping
// this next to printImportOffer means the offer text and runAllImports's
// fallthrough branch cannot drift apart silently.
func manualOnlyLabels(probes []importProbe) []string {
	var out []string
	for _, p := range probes {
		if _, ok := importersByHint[p.hint]; !ok {
			out = append(out, p.label)
		}
	}
	return out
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
	"shmem import --from claude-code": func() error { return runImportClaude("", time.Time{}, false, "") },
	"shmem import --from cursor":      func() error { return runImportCursor(time.Time{}, false, "") },
	"shmem import --from codex-cli":   func() error { return runImportCodex(time.Time{}, false, "") },
	"shmem import --from cline":       func() error { return runImportCline(time.Time{}, false, "") },
	"shmem import --from opencode":    func() error { return runImportOpenCode(time.Time{}, false, "") },
	"shmem import --from chatgpt":     func() error { return runImportChatGPT("", time.Time{}, false, "") },
}

// runAllImports runs every importer the probes detected, in sequence,
// with per-source-default routing. Default routing means:
//   - claude-code: one shmem project per Claude project
//   - cursor: one shmem project per workspace
//   - codex-cli: one shmem project per cwd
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

// skipImportPrompt suppresses the post-init import offer. Set by
// `shmem init --no-import`. This was an undocumented env var
// (SHMEM_INIT_NO_IMPORT_PROMPT) whose only setter in the tree was a test; a
// flag is discoverable in --help, which an env var nobody documented was not.
var skipImportPrompt bool

// maybeRunImports prompts the user (if interactive) to run the
// detected importers right now, then invokes runAllImports on accept.
// Silently skipped when:
//   - probes is empty
//   - --no-import was passed
//   - stdin is not a TTY (piped input, install manifests)
//
// The default answer on bare Enter is "yes" — we already know there's
// something useful to import; making the user type "y" is friction
// for the wedge moment.
func maybeRunImports(stdin io.Reader, stdout io.Writer, probes []importProbe) {
	if len(probes) == 0 {
		return
	}
	if skipImportPrompt {
		return
	}
	f, ok := stdin.(*os.File)
	if !ok || !isatty.IsTerminal(f.Fd()) {
		return
	}
	fmt.Fprint(stdout, "\nImport all detected sources now? [Y/n]: ")
	line, err := bufio.NewReader(stdin).ReadString('\n')
	if err != nil {
		return
	}
	answer := strings.TrimSpace(line)
	if answer != "" && !strings.HasPrefix(strings.ToLower(answer), "y") {
		fmt.Fprintln(stdout, "Skipped. Run any of the commands above when ready, or `shmem import --auto` to do them all.")
		return
	}
	if err := runAllImports(probes, stdout); err != nil {
		fmt.Fprintf(stdout, "\nOne or more imports reported an error (first: %v). Other sources still completed.\n", err)
	}
}
