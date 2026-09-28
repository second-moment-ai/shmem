package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/second-moment-ai/shmem/internal/permissions"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/sharing"
	"github.com/second-moment-ai/shmem/internal/staging"
)

// The read/plumbing subcommands of `shmem share`: status (also the bare
// verb), scan, log, rules, discard.

// renderShareStatus is bare `shmem share` — the git-status analog: a
// pure READ of the sharing workspace. Nothing is generated here;
// `shmem share scan` (or the session-end hook) creates nominations.
func renderShareStatus(asJSON bool) error {
	root := projects.GetShmemRoot()
	if err := staging.EnsureRulesFile(root); err != nil {
		return err
	}
	cfg, _ := staging.LoadRulesConfig(root)
	window := cfg.StatusWindow()

	ib, ierr := staging.Open(root)
	if ierr != nil {
		return ierr
	}
	pending, _ := ib.List(staging.StatusStaged)
	var autoShared []staging.Item
	if items, lerr := ib.List(staging.StatusAutoShared); lerr == nil {
		// A FIXED window, not a consumable cursor — an agent reading
		// status can't hide these.
		for _, it := range items {
			if time.Since(it.Created) < window {
				autoShared = append(autoShared, it)
			}
		}
	}
	ib.Close()

	if asJSON {
		return json.NewEncoder(os.Stdout).Encode(map[string]any{
			"nominations": pending, "auto_shared": autoShared,
			"auto_projects": autoProjects(cfg), "window": window.String(),
		})
	}

	where := "All projects"
	if cur := projects.GetCurrentProject(); cur != "default" {
		where = "project " + cur + " (current)"
	}
	fmt.Printf("On %s\n", where)

	if len(pending) == 0 {
		fmt.Println("No nominations pending — working tree clean.")
		fmt.Println("  (\"shmem share scan\" evaluates new facts; hooks run it after sessions)")
	} else {
		fmt.Println("Nominated to share:")
		fmt.Println("  (\"shmem share show <n-id>\" previews the exact content before you decide;")
		fmt.Printf("   \"shmem share <n-id>\" shares to %s — --to <project> to aim;\n", cfg.DefaultTarget())
		fmt.Println("   \"shmem share discard <n-id>\" to drop)")
		fmt.Println()
		// A nomination keeps the target aimed at scan time, so a rule
		// fix does not heal it — an unknown aim is marked here, before
		// a share is attempted. Checked only when a foreign target is
		// actually pending (zero network calls otherwise).
		resolver := sharing.NewTargetResolver()
		w := tabwriter.NewWriter(os.Stdout, 2, 4, 2, ' ', 0)
		for _, it := range pending {
			label := "span:"
			if it.DistilledID != "" {
				label = "distilled:"
			}
			detail := fmt.Sprintf("(%s · %d facts", it.ID, len(it.SourceIDs))
			if it.Rule != "" {
				detail += " · rule: " + truncateMiddle(it.Rule, 24)
			}
			if it.Target != "" {
				detail += " · → " + it.Target
				if chk := resolver.Check(it.Target); chk.Status == sharing.TargetUnknown {
					detail += " (unknown target — re-aim with --to)"
				}
			}
			detail += ")"
			if it.Note != "" {
				// Only a failed auto-share is BLOCKED; other notes (e.g.
				// a dropped aim) annotate a normal pending nomination.
				if strings.HasPrefix(it.Note, "auto-share blocked") {
					label = "blocked:"
				}
				detail += " — " + it.Note
			}
			fmt.Fprintf(w, "\t%s\t%s  %s\n", label, truncateMiddle(it.Title, 46), detail)
		}
		w.Flush()
	}

	if len(autoShared) > 0 {
		fmt.Println()
		fmt.Printf("Auto-shared in the last %s (retract with \"shmem unshare <fact-id>\"):\n", cfg.Settings.StatusWindow)
		for _, it := range autoShared {
			fmt.Printf("\tshared:  %s  (%s · %s · %s)\n",
				truncateMiddle(it.Title, 46), it.ID, it.Note, it.Created.Local().Format("01-02 15:04"))
		}
	}

	if raw := grantedProjects(); len(raw) > 0 {
		fmt.Println()
		fmt.Println("Project grants (captures into these are visible as they land):")
		for _, line := range raw {
			fmt.Printf("\t%s\n", line)
		}
	}

	fmt.Println()
	fmt.Print(rulesFooter(cfg))
	if last := staging.LastEval(root); !last.IsZero() {
		fmt.Printf(" Last scan %s.", last.Local().Format("15:04"))
	}
	fmt.Println()
	return nil
}

func newShareStatusCmd() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "status",
		Short: "Nominations awaiting a decision, recent auto-shares, and share config (same as bare 'shmem share')",
		RunE: func(cmd *cobra.Command, args []string) error {
			return renderShareStatus(asJSON)
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output JSON")
	return cmd
}

func autoProjects(cfg staging.RulesConfig) map[string]string {
	out := map[string]string{}
	for _, p := range cfg.Projects {
		if p.Mode == staging.ModeShare {
			target := p.Target
			if target == "" {
				target = cfg.DefaultTarget()
			}
			out[p.Project] = p.Mode + " → " + target
		}
	}
	return out
}

// grantedProjects lists own projects whose fact stream is visible to a
// group — any project carrying a grant. Derived, not configured: the
// grant IS the standing share.
func grantedProjects() []string {
	projectsRoot := projects.GetProjectsRoot()
	entries, err := os.ReadDir(projectsRoot)
	if err != nil {
		return nil
	}
	var out []string
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		pp, err := permissions.LoadProjectPermissions(projectsRoot + "/" + entry.Name())
		if err != nil || pp == nil || len(pp.Grants) == 0 {
			continue
		}
		var grants []string
		for _, g := range pp.Grants {
			grants = append(grants, g.Group+" ("+g.Perms+")")
		}
		out = append(out, entry.Name()+" → "+strings.Join(grants, ", "))
	}
	sort.Strings(out)
	return out
}

// rulesFooter renders the one-line config summary: how many rules of
// each kind are standing, so the reader knows what the scan does
// without opening the YAML.
func rulesFooter(cfg staging.RulesConfig) string {
	draft, share := 0, 0
	for _, r := range cfg.RulesFor("") {
		if r.Mode == staging.ModeShare {
			share++
		} else {
			draft++
		}
	}
	never := len(cfg.Never)
	for _, p := range cfg.Projects {
		never += len(p.Never)
		if p.Mode == staging.ModeShare {
			share++
		}
	}
	return fmt.Sprintf("Rules: %d draft · %d share · %d never.", draft, share, never)
}

// newShareScanCmd implements `shmem share scan` — the one nomination
// verb: evaluate new facts against the rules (respecting never-rules)
// and nominate spans or distilled facts (share-mode rules share
// immediately, loudly).
func newShareScanCmd() *cobra.Command {
	var since string
	var project string
	var quiet bool
	cmd := &cobra.Command{
		Use:   "scan",
		Short: "Evaluate new facts against your share rules, nominating (or auto-sharing)",
		RunE: func(cmd *cobra.Command, args []string) error {
			root := projects.GetShmemRoot()
			var sinceT time.Time
			if since != "" {
				t, err := parseTimeArg(since)
				if err != nil {
					return fmt.Errorf("invalid --since: %w", err)
				}
				sinceT = t
			}
			res, err := staging.Scan(root, projects.GetActiveDBPath(), getQALLM(getLLM()),
				sinceT, project, getCallerUser(), os.Getenv("SHMEM_CALLER_AGENT"))
			if err != nil {
				if quiet {
					return nil // hook-spawned: never noisy, never fatal
				}
				return err
			}
			if quiet {
				return nil
			}
			printScanResult(res)
			return nil
		},
	}
	cmd.Flags().StringVar(&since, "since", "", "Evaluate facts after this time (default: since last scan, or 24h)")
	cmd.Flags().StringVar(&project, "project", "", "Only facts from this project")
	cmd.Flags().BoolVar(&quiet, "quiet", false, "No output (hook mode)")
	return cmd
}

func printScanResult(res staging.ScanResult) {
	if res.Empty() {
		fmt.Printf("Scanned %d facts: nothing new to share.\n", res.Evaluated)
		printScanWarnings(res)
		return
	}
	fmt.Printf("Scanned %d facts:\n", res.Evaluated)
	for _, n := range res.Nominations {
		kind := "span"
		if n.Distilled {
			kind = "distilled"
		}
		detail := fmt.Sprintf("%s · %s of %d fact(s) · rule: %s", n.ID, kind, n.Facts, n.Rule)
		if n.Target != "" {
			detail += " · → " + n.Target
		}
		fmt.Printf("  nominated:  %s  (%s)\n", truncateMiddle(n.Title, 44), detail)
	}
	for _, n := range res.Updated {
		fmt.Printf("  updated:    %s  (%s — new facts merged in)\n", truncateMiddle(n.Title, 44), n.ID)
	}
	for _, a := range res.AutoShared {
		fmt.Printf("  shared:     %s  → %s  (%s · rule: %s)\n", truncateMiddle(a.Title, 44), a.Target, a.ID, a.Rule)
	}
	for _, id := range res.Blocked {
		fmt.Printf("  blocked:    %s  (auto-share failed closed; see: shmem share)\n", id)
	}
	printScanWarnings(res)
	if len(res.Nominations)+len(res.Updated) > 0 {
		fmt.Println("Review with: shmem share")
	}
}

func printScanWarnings(res staging.ScanResult) {
	for _, w := range res.Warnings {
		fmt.Fprintf(os.Stderr, "  warning:    %s\n", w)
	}
}

// newShareDiscardCmd implements `shmem share discard` — drop a
// nomination. Recorded privately; the same facts are never
// re-nominated.
func newShareDiscardCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "discard <n-id>",
		Short: "Drop a nomination (recorded privately; never re-nominated)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := staging.Discard(projects.GetShmemRoot(), args[0],
				getCallerUser(), os.Getenv("SHMEM_CALLER_AGENT")); err != nil {
				return err
			}
			fmt.Printf("Discarded %s\n", args[0])
			return nil
		},
	}
}

// newShareRulesCmd shows or edits share-rules.yml.
func newShareRulesCmd() *cobra.Command {
	var edit bool
	cmd := &cobra.Command{
		Use:   "rules",
		Short: "Show (or --edit) your share rules (share-rules.yml)",
		Long: `Shows the share-rules file (or opens it with --edit). The full spec:

  settings:
    status-window: 7d              # how far back status reports auto-shares
    default-target: team-memories  # target when no --to / target: is given

  rules:                           # evaluated against new facts on scan
    - title: milestones            # unique name; nominations cite it
      criteria: <natural language> # what the rule matches
      mode: draft                  # draft = nominate for review (default)
                                   # share = share immediately, loudly
      target: perf-notes           # optional; pre-aims nominations, and
                                   # is where share-mode rules share to

  never:                           # what must NOT be shared (global)
    - title: credentials
      criteria: secrets, tokens, API keys, passwords

  projects:                        # per-project configuration
    - project: my-project
      mode: share                  # auto-share nominations from it
      target: team-memories
      rules: [...]                 # evaluated only for this project
      never: [...]                 # TARGET-scoped: applies to everything
                                   # shared INTO this project, merged
                                   # with the global never rules

Resolution order: the matched rule's own mode/target beats the project
default, which beats the global default; an explicit --to beats all.
An explicit "mode: draft" pins review even under a project share
default. Never rules guide the scan and ride into distillations as
strict omissions; a manual single-fact share bypasses them (a
deliberate act) — deterministic .shmemignore filters still apply,
fail-closed, at the boundary.

Sharing is off by default: set SHMEM_SHARING=on (in ~/.shmem/.env or
your shell) to enable it. Once on, the nomination scan runs after
working sessions and only proposes — nothing shares without an
explicit act or a share-mode rule. SHMEM_SCAN=off silences just the
ambient scan while leaving the explicit verbs working.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			root := projects.GetShmemRoot()
			if err := staging.EnsureRulesFile(root); err != nil {
				return err
			}
			if edit {
				if err := openInEditor(staging.RulesPath(root)); err != nil {
					return err
				}
				// Rule-write time is the earliest a bad edit is knowable:
				// a parse error fails loudly, an unknown target warns —
				// not at share time, when the user is committed.
				cfg, err := staging.LoadRulesConfig(root)
				if err != nil {
					return err
				}
				warnUnknownRuleTargets(cfg)
				return nil
			}
			data, err := os.ReadFile(staging.RulesPath(root))
			if err != nil {
				return err
			}
			fmt.Printf("# %s\n\n%s", staging.RulesPath(root), string(data))
			if cfg, err := staging.LoadRulesConfig(root); err == nil {
				warnUnknownRuleTargets(cfg)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&edit, "edit", false, "Open the rules file in your editor")
	return cmd
}

// warnUnknownRuleTargets checks every target the rules file aims at
// against the remote's shared-project listing and warns on the ones the
// remote doesn't know — each is a rule whose nominations would be dead
// on arrival. Unverifiable (no remote, unreachable) stays silent: the
// server is the authority, and a network blip must not cry wolf.
func warnUnknownRuleTargets(cfg staging.RulesConfig) {
	resolver := sharing.NewTargetResolver()
	seen := map[string]bool{}
	for _, rt := range cfg.Targets() {
		key := rt.Where + "\x00" + rt.Target
		if seen[key] {
			continue
		}
		seen[key] = true
		if chk := resolver.Check(rt.Target); chk.Status == sharing.TargetUnknown {
			fmt.Fprintf(os.Stderr, "warning: %s aims at %q, which the remote doesn't know — %s\n",
				rt.Where, rt.Target, chk.Hint())
		}
	}
}

// newShareLogCmd implements `shmem share log` — ONE history of shared
// facts across everything you can see: share-events from every space
// held locally (yours and swept foreign ones), target always shown.
// --all adds private judgments (discards) from the local ledger — those
// never replicate.
func newShareLogCmd() *cobra.Command {
	var project string
	var all bool
	var asJSON bool

	cmd := &cobra.Command{
		Use:   "log",
		Short: "History of shared facts (everything you can see; --all adds private judgments)",
		RunE: func(cmd *cobra.Command, args []string) error {
			return renderShareLog(project, all, asJSON)
		},
	}
	cmd.Flags().StringVar(&project, "project", "", "Only events from this shared project")
	cmd.Flags().BoolVar(&all, "all", false, "Include private judgments (discards) that never leave this machine")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output JSON")
	return cmd
}

func renderShareLog(project string, all, asJSON bool) error {
	rows, err := sharing.NewPublisher().ShareLog(project, all)
	if err != nil {
		return err
	}

	if asJSON {
		return json.NewEncoder(os.Stdout).Encode(rows)
	}
	if len(rows) == 0 {
		fmt.Println("No shared history yet. See: shmem share")
		return nil
	}
	w := tabwriter.NewWriter(os.Stdout, 2, 4, 2, ' ', 0)
	fmt.Fprintln(w, "WHEN\tACTOR\tEVENT\tFACT\tN\tTARGET\tSNIPPET")
	spanned := false
	for _, r := range rows {
		note := ""
		if r.Private {
			note = " (private)"
		}
		// The FACT column is the FULL span-head id — copyable straight
		// into `shmem unshare` (any member retracts the whole span). A
		// span of >1 is marked * ; `shmem share show <id>` lists it.
		factCol := r.FactID
		if len(r.FactIDs) > 1 {
			factCol += "*"
			spanned = true
		}
		fmt.Fprintf(w, "%s\t%s\t%s%s\t%s\t%s\t%s\t%s\n",
			r.When.Local().Format("2006-01-02 15:04"), r.Actor, r.Event, note,
			factCol, r.Count, r.Target, truncateMiddle(r.Snippet, 40))
	}
	if err := w.Flush(); err != nil {
		return err
	}
	if spanned {
		fmt.Println("\n  * a span share — the id shown retracts the whole span; " +
			"`shmem share show <id>` lists its members.")
	}
	return nil
}

// truncateMiddle shortens s to max runes keeping both ends visible.
func truncateMiddle(s string, max int) string {
	r := []rune(s)
	if len(r) <= max || max < 5 {
		return s
	}
	half := (max - 1) / 2
	return string(r[:half]) + "…" + string(r[len(r)-(max-1-half):])
}
