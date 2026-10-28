package cli

import (
	"bufio"
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/second-moment-ai/shmem/internal/caller"
	"github.com/second-moment-ai/shmem/internal/distill"
	"github.com/second-moment-ai/shmem/internal/permissions"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/shares"
	"github.com/second-moment-ai/shmem/internal/sharing"
	"github.com/second-moment-ai/shmem/internal/staging"
)

// newShareCmd implements `shmem share` — the one gate through which
// anything becomes visible beyond this machine. The shared unit is the
// fact, and a share moves a MEMBERSHIP: the fact joins the target
// project (same id everywhere, no copies). Bare `shmem share` is a pure
// read (status). Every action is recorded in the append-only ledger.
func newShareCmd() *cobra.Command {
	f := &shareFlags{}
	cmd := &cobra.Command{
		Use:   "share [<fact-id>...]",
		Short: "Share facts to a target project (bare: status; --since/--about distills first)",
		Long: `Shares facts into a target project. Nothing leaves this machine except
through this command (or a rule you explicitly set to share mode); every
action lands in the append-only ledger.

A share moves a membership: the fact joins the target project under its
one global id — no copies, no forks. Unsharing removes the membership
everywhere; --amend retracts, opens $EDITOR, and shares the revision.

A bare target name is a project in your own root (the default target is
created on first use; explicit --to targets must exist — pass --create
to make one). Grant readers with 'shmem project share <p> -g <group>
-p r|rw'. An owner-qualified target ("dan/team-wiki") shares into
another user's project, which needs a write grant there.

Examples:
  shmem share                                # status: nominations, auto-shares, config
  shmem share n-1a2b3c4d                     # share a nomination (span or distilled fact)
  shmem share 25c87a9d-…                     # share one fact → default target
  shmem share 25c87a9d-… eb4955b3-… --to dan/team-wiki   # a span, elsewhere
  shmem share --since 2h --about "flock bug" # distill a window into one fact, share it
  shmem share --since 2h --draft             # distill but don't share yet
  shmem share <fact-id> --edit               # revise in $EDITOR; the revision ships
  shmem share --amend <fact-id>              # retract-and-replace: unshare, edit, re-share
  shmem share show <fact-id>                 # where is this fact visible right now?`,
		Args: cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			// Identity pre-flight on the write paths only, and before
			// distillation spends an LLM call. Read-only subcommands
			// (status/log/show/rules) skip it: no reason to make them
			// wait on a network round-trip. --draft mints without
			// sharing, so it is a read path for this purpose.
			writes := f.amend != "" || len(args) > 0 || ((f.since != "" || f.about != "") && !f.draft)
			if writes {
				if err := warnOnIdentityMismatch(cmd.Context()); err != nil {
					return err
				}
			}
			switch {
			case f.amend != "":
				if len(args) > 0 {
					return fmt.Errorf("--amend takes the fact to amend as its value, not positional args")
				}
				return runShareAmend(f)
			case len(args) > 0:
				return runShareSpan(args, f)
			case f.since != "" || f.about != "":
				return runShareDistill(f)
			default:
				return renderShareStatus(false)
			}
		},
	}
	cmd.PersistentPreRunE = func(cmd *cobra.Command, args []string) error {
		if staging.SharingDisabled() {
			return staging.ErrSharingDisabled
		}
		if hostedEnabled() {
			ensureShareWorkspaceMoved(cmd.Context())
		}
		return nil
	}
	cmd.Flags().StringArrayVar(&f.to, "to", nil, "Target project (bare name = yours, owner/name = a co-writable space); repeatable")
	cmd.Flags().BoolVar(&f.create, "create", false, "Create an explicit --to project that doesn't exist yet")
	cmd.Flags().StringVar(&f.since, "since", "", "Distill facts after this time (RFC3339 or relative: 2h, 1d) into one fact")
	cmd.Flags().StringVar(&f.about, "about", "", "Focus the distillation on a topic")
	cmd.Flags().BoolVar(&f.edit, "edit", false, "Open in $EDITOR first; the edited revision is what ships")
	cmd.Flags().BoolVar(&f.draft, "draft", false, "Mint the distilled fact but don't share it")
	cmd.Flags().StringVar(&f.amend, "amend", "", "Retract-and-replace an already-shared fact (opens $EDITOR)")
	cmd.Flags().IntVar(&f.maxFacts, "max-facts", 400, "Maximum facts to gather with --since/--about")
	cmd.AddCommand(newShareProjectCmd(), newShareStatusCmd(), newShareScanCmd(),
		newShareLogCmd(), newShareRulesCmd(), newShareDiscardCmd(), newShareShowCmd())
	return cmd
}

type shareFlags struct {
	to       []string
	create   bool
	since    string
	about    string
	edit     bool
	draft    bool
	amend    string
	maxFacts int
}

// resolveTargets returns the share targets and validates explicit --to
// names: a deliberate aim at a project that doesn't exist is more
// likely a typo than an intent to create — --create says otherwise.
// The default target (no --to) auto-creates, as does a nomination's
// pre-aimed target.
func (f *shareFlags) resolveTargets(preAimed string) ([]string, error) {
	if len(f.to) == 0 {
		if preAimed != "" {
			return []string{preAimed}, nil
		}
		return []string{defaultShareTarget()}, nil
	}
	for _, t := range f.to {
		if _, _, isForeign := permissions.ParseProjectRef(t); isForeign {
			continue // foreign refs are validated server-side
		}
		if f.create {
			continue
		}
		path, err := projects.GetProjectPath(t)
		if err != nil {
			return nil, err
		}
		if _, err := os.Stat(path); os.IsNotExist(err) {
			return nil, fmt.Errorf("project %q does not exist — create it first (shmem admin project create %s) or pass --create", t, t)
		}
	}
	return f.to, nil
}

func defaultShareTarget() string {
	if cfg, err := staging.LoadRulesConfig(projects.GetShmemRoot()); err == nil {
		return cfg.DefaultTarget()
	}
	return sharing.DefaultSpace
}

// runShareSpan shares existing facts as-is — or, with --edit, distills
// them by hand: the span opens as one buffer and the saved content
// ships as a single new fact carrying the span as provenance.
func runShareSpan(ids []string, f *shareFlags) error {
	p := sharing.NewPublisher()

	// A single n- id names a nomination: it resolves to its span (or
	// its distilled fact) and may carry a pre-aimed target.
	nomID := ""
	preAimed := ""
	if len(ids) == 1 && strings.HasPrefix(ids[0], "n-") {
		nomID = ids[0]
		resolved, target, err := staging.ResolveNominationID(p.Root, nomID)
		if err != nil {
			return err
		}
		ids, preAimed = resolved, target
	}
	targets, err := f.resolveTargets(preAimed)
	if err != nil {
		return err
	}

	facts, err := p.LoadFacts(ids)
	if err != nil {
		return err
	}

	shareIDs := ids
	if f.edit {
		var parts []string
		for _, fact := range facts {
			parts = append(parts, strings.TrimSpace(fact.Content))
		}
		trailer := []string{fmt.Sprintf("Sharing %d fact(s) → %s", len(ids), strings.Join(targets, ", "))}
		edited, aborted, err := editFactContent(strings.Join(parts, "\n\n---\n\n"), trailer)
		if err != nil {
			return err
		}
		if aborted {
			fmt.Println("Aborted (empty buffer). Nothing shared.")
			return nil
		}
		if len(ids) != 1 || edited != strings.TrimSpace(facts[0].Content) {
			// The edit minted new content: a new fact ships (for a
			// span, with the span as provenance). Unchanged single
			// facts share as-is.
			meta := map[string]string{}
			if len(ids) > 1 {
				meta["distilled_from"] = strings.Join(ids, ",")
			}
			newID, err := p.MintFact(edited, facts[0].Project, meta)
			if err != nil {
				return err
			}
			shareIDs = []string{string(newID)}
		}
	}

	for _, target := range targets {
		res, err := p.Share(shareIDs, target)
		if err != nil {
			if nomID != "" && target == preAimed {
				// The aim was copied from a rule at scan time; fixing the
				// rule does not retarget a staged nomination.
				return fmt.Errorf("%w\n  the target was pre-aimed by a rule at scan time — fix the rule (shmem share rules --edit), then re-aim: shmem share %s --to <target>", err, nomID)
			}
			return err
		}
		printShareResult(res)
	}
	if nomID != "" {
		staging.ResolveNomination(p.Root, nomID)
	} else {
		// Resolve by the ORIGINAL nominated ids, not shareIDs: an --edit
		// that changed content mints a fresh fact whose id matches no
		// pending nomination (ResolveNomination keys on nomination id,
		// distilled id, or source-id membership), so the nomination that
		// covered the original fact would linger forever. The original ids
		// are what a pending nomination's span holds.
		for _, id := range ids {
			staging.ResolveNomination(p.Root, id, targets...)
		}
	}
	return nil
}

// runShareDistill gathers a window of facts, distills them into ONE new
// fact (with the window as provenance), and shares it — the squash
// commit. --draft stops after minting; --edit reviews before sharing.
func runShareDistill(f *shareFlags) error {
	since := f.since
	if since == "" {
		since = "4h"
	}
	sinceT, err := parseTimeArg(since)
	if err != nil {
		return fmt.Errorf("invalid --since: %w", err)
	}
	targets, err := f.resolveTargets("")
	if err != nil {
		return err
	}
	project := projects.GetCurrentProject()
	if project == "default" {
		project = ""
	}
	facts, err := gatherFactsSince(sinceT, f.maxFacts, project)
	if err != nil {
		return err
	}
	if len(facts) == 0 {
		return fmt.Errorf("no facts found since %s — widen --since", since)
	}
	fmt.Fprintf(os.Stderr, "Distilling %d facts…\n", len(facts))

	// The never-criteria protecting EVERY named target ride into the
	// distillation as strict omissions — one distilled fact reaches
	// them all, so it must satisfy the strictest destination.
	var omissions []string
	if cfg, cerr := staging.LoadRulesConfig(projects.GetShmemRoot()); cerr == nil {
		seen := map[string]bool{}
		for _, t := range targets {
			for _, r := range cfg.NeverFor(t) {
				if !seen[r.Criteria] {
					seen[r.Criteria] = true
					omissions = append(omissions, r.Criteria)
				}
			}
		}
	}
	title, body, err := distill.Distill(getSweepLLM(getLLM()), facts, f.about, omissions)
	if err != nil {
		return err
	}
	content := "# " + title + "\n\n" + body

	var srcIDs []string
	for _, fact := range facts {
		srcIDs = append(srcIDs, string(fact.ID))
	}

	if f.edit {
		trailer := []string{
			fmt.Sprintf("Distilled from %d facts (provenance stays on your machine)", len(srcIDs)),
			"Target(s): " + strings.Join(targets, ", "),
		}
		edited, aborted, err := editFactContent(content, trailer)
		if err != nil {
			return err
		}
		if aborted {
			fmt.Println("Aborted (empty buffer). Nothing minted, nothing shared.")
			return nil
		}
		content = edited
	}

	p := sharing.NewPublisher()
	newID, err := p.MintFact(content, project, map[string]string{
		"distilled_from": strings.Join(srcIDs, ","),
	})
	if err != nil {
		return err
	}

	if f.draft {
		fmt.Printf("Distilled %d facts into %s (a local fact — nothing shared).\n", len(srcIDs), newID)
		fmt.Printf("  share with: shmem share %s\n", newID)
		return nil
	}
	for _, target := range targets {
		res, err := p.Share([]string{string(newID)}, target)
		if err != nil {
			return err
		}
		printShareResult(res)
	}
	return nil
}

// runShareAmend is retract-and-replace: unshare the fact from every
// space it's currently in, open $EDITOR on its content, mint the saved
// revision as a new fact, and share that to the same spaces. Append-
// only throughout — the original stays in your store, the audience sees
// an unshare followed by a share. With a write grant this also revises
// ANOTHER author's fact (the replica is already in your store).
func runShareAmend(f *shareFlags) error {
	p := sharing.NewPublisher()

	memberships, err := p.SharesOf(f.amend)
	if err != nil {
		return err
	}
	if len(memberships) == 0 {
		return fmt.Errorf("%s is not currently shared anywhere — use 'shmem share %s --edit' to revise-and-share a private fact", f.amend, f.amend)
	}
	if len(f.to) > 0 {
		return fmt.Errorf("--to cannot be combined with --amend: the revision replaces the fact in every space it's in (unshare and share again to change spaces)")
	}
	var targetList []string
	for _, m := range memberships {
		targetList = append(targetList, m.Project)
	}

	facts, err := p.LoadFacts([]string{f.amend})
	if err != nil {
		return err
	}

	trailer := []string{
		fmt.Sprintf("Amending %s — retracts the original and shares the saved revision", f.amend),
		"Space(s): " + strings.Join(targetList, ", "),
	}
	edited, aborted, err := editFactContent(facts[0].Content, trailer)
	if err != nil {
		return err
	}
	if aborted {
		fmt.Println("Aborted (empty buffer). Nothing retracted, nothing shared.")
		return nil
	}

	// Mint the revision FIRST, then retract-and-replace one space at a
	// time, continuing past per-space failures — aborting midway would
	// leave later spaces retracted with no replacement (or worse,
	// discard the edit entirely).
	newID, err := p.MintFact(edited, facts[0].Project, nil)
	if err != nil {
		return err
	}
	fmt.Printf("Amending %s → %s (retract-and-replace in %s)\n",
		f.amend, newID, strings.Join(targetList, ", "))
	var failures []string
	for _, target := range targetList {
		if _, err := p.Unshare([]string{f.amend}, target); err != nil {
			failures = append(failures, fmt.Sprintf("%s: retract failed: %v", target, err))
			continue
		}
		res, err := p.Share([]string{string(newID)}, target)
		if err != nil {
			failures = append(failures, fmt.Sprintf("%s: RETRACTED but re-share failed: %v — finish with: shmem share %s --to %s", target, err, newID, target))
			continue
		}
		printShareResult(res)
	}
	if len(failures) > 0 {
		return fmt.Errorf("amend incomplete in %d of %d space(s):\n  %s",
			len(failures), len(targetList), strings.Join(failures, "\n  "))
	}
	return nil
}

// newShareShowCmd implements `shmem share show <id>` — inspect one fact
// OR one staged nomination (dispatched on the `n-` prefix). Both render
// the same shape: a metadata header (where it's visible, or that it's
// staged) followed by the full content, paged at a TTY. The header holds
// the actionable next step (retract / share) so a long body can't push it
// off screen.
func newShareShowCmd() *cobra.Command {
	var noPager bool
	cmd := &cobra.Command{
		Use:   "show <id>",
		Short: "Inspect a fact or nomination: where it's visible (or staged), plus its full content",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id := args[0]
			var out strings.Builder
			if strings.HasPrefix(id, "n-") {
				p, err := staging.PreviewNomination(projects.GetShmemRoot(), projects.GetActiveDBPath(),
					id, os.Getenv("SHMEM_CALLER_USER"), caller.Agent())
				if err != nil {
					return err
				}
				renderNominationPreview(&out, p)
			} else {
				v, err := sharing.NewPublisher().VisibilityOf(id)
				if err != nil {
					return err
				}
				renderFactVisibility(&out, v)
			}
			pageOrPrint(out.String(), noPager)
			return nil
		},
	}
	cmd.Flags().BoolVar(&noPager, "no-pager", false, "print directly instead of through $PAGER/less")
	return cmd
}

const showRule = "────────────────────────────────────────────────────────────"

// renderFactVisibility renders a fact: where it's visible (with the
// retract action in the header, before the content), then the body.
func renderFactVisibility(b *strings.Builder, v sharing.Visibility) {
	fmt.Fprintf(b, "%q (%s)\n", v.Snippet, v.FactID)
	if len(v.Placements) == 0 {
		b.WriteString("  private — no audience-bearing space holds it.\n")
	} else {
		for _, pl := range v.Placements {
			audience := ""
			if len(pl.Audience) > 0 {
				audience = " → " + strings.Join(pl.Audience, ", ")
			}
			fmt.Fprintf(b, "  in %s%s — shared %s by %s\n", pl.Project, audience,
				pl.TS.Local().Format("2006-01-02 15:04"), pl.Actor)
		}
		b.WriteString("  retract: shmem unshare " + v.FactID + "\n")
	}
	b.WriteString("\n" + showRule + "\n")
	writeBody(b, v.Content)
}

// renderNominationPreview renders a staged nomination: its metadata and
// next steps in the header, then the exact content sharing it would ship
// (the distilled fact, or every fact in the verbatim span).
func renderNominationPreview(b *strings.Builder, p staging.Preview) {
	kind := fmt.Sprintf("span of %d fact(s)", p.SourceCount)
	if p.Distilled {
		kind = "distilled fact"
	}
	target := p.Target
	if target == "" {
		target = "(default target at share time)"
	}
	disposition := "staged — not shared yet"
	if p.Status != "" && p.Status != staging.StatusStaged {
		disposition = "no longer staged (" + p.Status + ")"
	}
	fmt.Fprintf(b, "%q (%s)\n", p.Title, p.ID)
	fmt.Fprintf(b, "  %s · %s · rule: %s → %s\n", disposition, kind, p.Rule, target)
	if p.Status == "" || p.Status == staging.StatusStaged {
		fmt.Fprintf(b, "  share: shmem share %s   ·   discard: shmem share discard %s\n", p.ID, p.ID)
	}
	if len(p.Dropped) > 0 {
		fmt.Fprintf(b, "  ⚠ %d fact(s) blocked by a drop rule for %s — not shown, would not ship\n", len(p.Dropped), target)
	}
	b.WriteString("\n" + showRule + "\n")
	if len(p.Facts) == 0 {
		b.WriteString("(nothing would ship — every fact is blocked by a drop rule)\n")
	}
	for i, f := range p.Facts {
		if len(p.Facts) > 1 {
			fmt.Fprintf(b, "── fact %d/%d (%s) ──\n", i+1, len(p.Facts), f.ID)
		}
		writeBody(b, f.Content)
		if len(p.Facts) > 1 && i < len(p.Facts)-1 {
			b.WriteString("\n")
		}
	}
}

func writeBody(b *strings.Builder, content string) {
	b.WriteString(content)
	if !strings.HasSuffix(content, "\n") {
		b.WriteString("\n")
	}
}

func printShareResult(res sharing.Result) {
	fmt.Printf("Shared %d fact(s) → %s\n", len(res.FactIDs), res.Target)
	fmt.Printf("  %q (%s)\n", res.Snippet, res.FactIDs[0])
	for _, note := range res.RedactionNotes {
		fmt.Printf("  note: %s\n", note)
	}
	if res.GrantWarning != "" {
		fmt.Printf("  note: %s\n", res.GrantWarning)
	}
}

func newShareProjectCmd() *cobra.Command {
	var with string
	var perm string

	cmd := &cobra.Command{
		Use:   "project <name>",
		Short: "Project grant: give a group standing access to a project",
		Long: `Grants a group access to the project: they can read every fact in it,
and every FUTURE fact captured into it is visible as it lands — the
grant IS the standing share. This is the tight-trust "shared notebook"
mode. The grant is recorded in the ledger; revoke with
'shmem unshare project <name>'.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if with == "" {
				return fmt.Errorf("--with <owner/group> is required")
			}
			project := args[0]
			if err := shareProjectEverywhere(cmd, project, with, perm); err != nil {
				return err
			}
			audience := sharing.NormalizeGroup(with)
			if _, err := shares.AppendUnder(projects.GetShmemRoot(), shares.Entry{
				ActorUser:  getCallerUser(),
				ActorAgent: caller.Agent(),
				Action:     shares.ActionProjectShare,
				Unit:       shares.UnitProject,
				Selector:   project,
				Target:     audience,
				Note:       "project grant, permission " + perm,
			}); err != nil {
				return err
			}
			fmt.Printf("Project grant: %q shared with %s (%s)\n", project, audience, perm)
			fmt.Println("  every capture into this project is visible to the group as it lands.")
			fmt.Printf("  revoke: shmem unshare project %s\n", project)
			return nil
		},
	}
	cmd.Flags().StringVar(&with, "with", "", "Group to share with (owner/name), required")
	cmd.Flags().StringVarP(&perm, "permission", "p", "r", "Permission: r (read) or rw (read-write: members can share into and retract from the project)")
	return cmd
}

// newUnshareCmd implements `shmem unshare` — retraction. Removing the
// membership pulls the fact out of the space: replicas drop it on their
// next sync, and the retraction is a visible event in the space log.
// Bytes a teammate's machine already holds are theirs until that sync.
func newUnshareCmd() *cobra.Command {
	var from string
	var only bool
	var everywhere bool
	var yes bool
	cmd := &cobra.Command{
		Use:   "unshare <fact-id>",
		Short: "Retract a shared fact (confirmed; the retraction is visible)",
		Long: `Retracts a shared fact from a target project. A fact shared as part of
a SPAN retracts the whole span by default — any member id names it;
--only retracts just the named fact. --from picks the space when the
fact is in several; --everywhere retracts from all of them. With write
access to a space you can retract ANOTHER author's fact; the act is
stamped with your identity in the space log.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			p := sharing.NewPublisher()
			factID := args[0]

			memberships, err := p.SharesOf(factID)
			if err != nil {
				return err
			}
			if len(memberships) == 0 {
				return fmt.Errorf("%s is not currently shared anywhere", factID)
			}

			var targets []string
			switch {
			case everywhere:
				for _, m := range memberships {
					targets = append(targets, m.Project)
				}
			case from != "":
				found := false
				for _, m := range memberships {
					if m.Project == from {
						found = true
						break
					}
				}
				if !found {
					return fmt.Errorf("%s is not in %s", factID, from)
				}
				targets = []string{from}
			case len(memberships) == 1:
				targets = []string{memberships[0].Project}
			default:
				var spaces []string
				for _, m := range memberships {
					spaces = append(spaces, m.Project)
				}
				return fmt.Errorf("%s is in %d spaces (%s) — pick one with --from, or --everywhere",
					factID, len(memberships), strings.Join(spaces, ", "))
			}

			snippet := ""
			if facts, ferr := p.LoadFacts([]string{factID}); ferr == nil {
				snippet = sharing.Snippet(facts[0])
			}

			confirm := bufio.NewReader(os.Stdin)
			for _, target := range targets {
				// A span member retracts the whole span unless --only:
				// half a story is worse than none.
				ids := []string{factID}
				if !only {
					ids = p.SpanOf(factID, target)
				}

				if !yes {
					what := fmt.Sprintf("%q (%s)", snippet, factID)
					if len(ids) > 1 {
						what = fmt.Sprintf("%q and its span (%d facts)", snippet, len(ids))
					}
					fmt.Printf("Unshare %s from %s? [y/N] ", what, target)
					line, _ := confirm.ReadString('\n')
					switch strings.ToLower(strings.TrimSpace(line)) {
					case "y", "yes":
					default:
						fmt.Println("Aborted.")
						return nil
					}
				}

				res, err := p.Unshare(ids, target)
				if err != nil {
					return err
				}
				fmt.Printf("Unshared %d fact(s) from %s\n", len(res.FactIDs), res.Target)
				if len(res.RemainsIn) > 0 {
					fmt.Printf("  note: still visible in %s — unshare there too, or use --everywhere\n",
						strings.Join(res.RemainsIn, ", "))
				}
			}
			fmt.Println("  replicas drop it on their next sync; the retraction is visible in the")
			fmt.Println("  shared log. Bytes never re-synced are theirs.")
			return nil
		},
	}
	cmd.PersistentPreRunE = func(cmd *cobra.Command, args []string) error {
		if staging.SharingDisabled() {
			return staging.ErrSharingDisabled
		}
		return nil
	}
	cmd.Flags().StringVar(&from, "from", "", "Space to unshare from (default when the fact is in exactly one)")
	cmd.Flags().BoolVar(&only, "only", false, "Retract only this fact, not the span it was shared with")
	cmd.Flags().BoolVar(&everywhere, "everywhere", false, "Retract from every space the fact is in")
	cmd.Flags().BoolVar(&yes, "yes", false, "Skip the confirmation prompt")
	cmd.AddCommand(newUnshareProjectCmd())
	return cmd
}

func newUnshareProjectCmd() *cobra.Command {
	var group string
	cmd := &cobra.Command{
		Use:   "project <name>",
		Short: "Revoke a project grant (all groups, or one with --group)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			project := args[0]
			root := projects.GetShmemRoot()

			ledger, err := shares.Open(root)
			if err != nil {
				return err
			}
			rules, _ := ledger.List(shares.Filter{Selector: project, Action: shares.ActionProjectShare, Limit: 1})
			ledger.Close()
			audience := ""
			if len(rules) > 0 {
				audience = rules[0].Target
			}

			if err := unshareProjectEverywhere(cmd, project, group); err != nil {
				return err
			}
			if _, err := shares.AppendUnder(root, shares.Entry{
				ActorUser:  getCallerUser(),
				ActorAgent: caller.Agent(),
				Action:     shares.ActionProjectUnshare,
				Unit:       shares.UnitProject,
				Selector:   project,
				Target:     audience,
			}); err != nil {
				return err
			}
			fmt.Printf("Revoked the grant on project %q — captures into it are private again\n", project)
			return nil
		},
	}
	cmd.Flags().StringVar(&group, "group", "", "Revoke only this group's grant (default: all groups)")
	return cmd
}

// --- shared helpers ---

// shareProjectEverywhere mirrors the existing dual-route share used by
// `shmem project share`, so the grant and the ledger agree.
func shareProjectEverywhere(cmd *cobra.Command, project, group, perm string) error {
	if hostedEnabled() {
		_, err := callRemoteTool(cmd.Context(), "share_project", map[string]any{
			"project": project, "group": group, "permission": perm,
		})
		if err == nil {
			mirrorGrantLocally(project, group, perm)
		}
		return err
	}
	user := getCallerUser()
	if user == "" {
		return fmt.Errorf("SHMEM_CALLER_USER must be set to share")
	}
	projectPath, err := projects.GetProjectPath(project)
	if err != nil {
		return err
	}
	if _, err := os.Stat(projectPath); os.IsNotExist(err) {
		return fmt.Errorf("project '%s' not found", project)
	}
	return permissions.ShareProject(getShmemRoot(), projectPath, user, user, group, perm)
}

func unshareProjectEverywhere(cmd *cobra.Command, project, group string) error {
	if hostedEnabled() {
		args := map[string]any{"project": project}
		if group != "" {
			args["group"] = group
		}
		_, err := callRemoteTool(cmd.Context(), "unshare_project", args)
		if err == nil {
			removeGrantMirror(project, group)
		}
		return err
	}
	user := getCallerUser()
	projectPath, err := projects.GetProjectPath(project)
	if err != nil {
		return err
	}
	return permissions.UnshareProject(projectPath, user, user, group)
}
