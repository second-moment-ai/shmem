package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/second-moment-ai/shmem/internal/ignoresync"
	"github.com/second-moment-ai/shmem/internal/permissions"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/sharing"
	"github.com/second-moment-ai/shmem/internal/staging"
	"github.com/second-moment-ai/shmem/internal/types"
)

// newShareCmd implements `shmem share` — the one gate through which
// anything becomes visible to anyone else. The shared unit is the
// fact, and a share moves a MEMBERSHIP: the fact joins the target
// project (same id everywhere, no copies). Bare `shmem share` is a pure
// read (status). Every action is recorded in the append-only ledger.
func newShareCmd() *cobra.Command {
	f := &shareFlags{}
	cmd := &cobra.Command{
		Use:   "share [<fact-id>...]",
		Short: "Share facts to a target project (bare: status; --since/--about distills first)",
		Long: `Shares facts into a target project. Sharing runs on your shmem server, in
your account, so it needs one (shmem login), and is off until you turn it
on (shmem share enable). Nothing is shared except through this command,
an agent's share tool, or a rule you explicitly set to share mode; every
action lands in your private ledger.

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
  shmem share n-1a2b3c4d                     # share a nomination (span or narration)
  shmem share 25c87a9d-…                     # share one fact → default target
  shmem share 25c87a9d-… eb4955b3-… --to dan/team-wiki   # a span, elsewhere
  shmem share --since 2h --about "flock bug" # distill a window into one fact, share it
  shmem share --since 2h --draft             # distill but don't share yet
  shmem share <fact-id> --edit               # revise in $EDITOR; the revision ships
  shmem share --amend <fact-id>              # retract-and-replace: unshare, edit, re-share
  shmem share show <fact-id>                 # where is this fact visible right now?
  shmem share link <fact-id> --to <target>   # the link to paste in Slack, for one target
  shmem share enable                         # turn sharing on for your account`,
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
				return runShareAmend(cmd.Context(), f)
			case len(args) > 0:
				return runShareSpan(cmd.Context(), args, f)
			case f.since != "" || f.about != "":
				return runShareDistill(cmd.Context(), f)
			default:
				return renderShareStatus(cmd.Context(), false)
			}
		},
	}
	cmd.PersistentPreRunE = requireShareServer
	cmd.Flags().StringArrayVar(&f.to, "to", nil, "Target project (bare name = yours, owner/name = a co-writable space); repeatable")
	cmd.Flags().BoolVar(&f.create, "create", false, "Create an explicit --to project that doesn't exist yet")
	cmd.Flags().StringVar(&f.since, "since", "", "Distill facts after this time into one fact (default 4h): "+timeArgHelp)
	cmd.Flags().StringVar(&f.about, "about", "", "Focus the distillation on a topic")
	cmd.Flags().BoolVar(&f.edit, "edit", false, "Open in $EDITOR first; the edited revision is what ships")
	cmd.Flags().BoolVar(&f.draft, "draft", false, "Mint the distilled fact but don't share it")
	cmd.Flags().StringVar(&f.amend, "amend", "", "Retract-and-replace an already-shared fact (opens $EDITOR)")
	cmd.AddCommand(newShareProjectCmd(), newShareStatusCmd(), newShareScanCmd(),
		newShareLogCmd(), newShareRulesCmd(), newShareDiscardCmd(), newShareForgetCmd(), newShareShowCmd(), newShareLinkCmd(),
		newShareEnableCmd(true), newShareEnableCmd(false), newShareFetchUpdatesCmd())
	return cmd
}

type shareFlags struct {
	to     []string
	create bool
	since  string
	about  string
	edit   bool
	draft  bool
	amend  string
}

// resolveTargets returns the targets to share to: the --to targets, or
// "" for the server to pick (a nomination's pre-aimed target, else the
// default target). An explicit bare --to must already exist: a
// deliberate aim at a project that doesn't is more likely a typo than an
// intent to create — --create says otherwise. The server creates the
// default and pre-aimed targets on first use.
func (f *shareFlags) resolveTargets(ctx context.Context) ([]string, error) {
	if len(f.to) == 0 {
		return []string{""}, nil
	}
	for _, t := range f.to {
		// An empty --to is the configured default target, which the
		// server resolves; only a target naming the default project,
		// bare or with this account as owner, is refused here, as
		// share_facts refuses both.
		if t != "" {
			if err := projects.ShareTargetError(sharing.Publisher{}.OwnTarget(t)); err != nil {
				return nil, err
			}
		}
		if _, _, isForeign := permissions.ParseProjectRef(t); isForeign || f.create {
			continue // foreign refs are checked by the server against your grant
		}
		if _, err := shareTool(ctx, "project_info", map[string]any{"name": t}, nil); err != nil {
			if strings.Contains(err.Error(), "not found") {
				return nil, fmt.Errorf("project %q does not exist — create it first (shmem admin project create %s) or pass --create", t, t)
			}
			return nil, shareErr(err)
		}
	}
	return f.to, nil
}

// shareTo shares ids (or a nomination) to each target. edited, when set,
// is the user's revision: it ships as one new fact, minted by the first
// share, and the later targets get that fact. A nomination is resolved
// by the first share; the later targets get the facts that share
// placed, so they ship exactly what it did (its tool calls collapsed or
// not, as the nomination's rule says).
func shareTo(ctx context.Context, ids []string, nomID string, targets []string, edited string) error {
	for _, target := range targets {
		args := map[string]any{}
		if nomID != "" {
			args["nomination_id"] = nomID
		} else {
			args["fact_ids"] = ids
		}
		if target != "" {
			args["to"] = target
		}
		if edited != "" {
			args["edited_content"] = edited
		}
		var res shareResult
		if _, err := shareTool(ctx, "share_facts", args, &res); err != nil {
			if nomID != "" && target == "" && !errors.As(err, new(*ignoresync.ShareBlockedError)) {
				// The aim was copied from a rule at scan time, or chosen
				// since; fixing the rule does not retarget a staged
				// nomination.
				return fmt.Errorf("%w\n  a nomination keeps the target it is aimed at (its rule's, or the one it was moved to) — share it elsewhere: shmem share %s --to <target>, or move it from the dashboard's Sharing tab", shareErr(err), nomID)
			}
			return shareErr(err)
		}
		printShareResult(res)
		if (edited != "" || nomID != "") && len(res.FactIDs) > 0 {
			// The revision, or the nomination as shipped, exists now:
			// share those facts to the rest.
			ids, edited = res.FactIDs, ""
		}
		nomID = ""
	}
	return nil
}

// runShareSpan shares existing facts as-is — or, with --edit, distills
// them by hand: the span opens as one buffer and the saved content
// ships as a single new fact carrying the span as provenance. A single
// n- id names a nomination.
func runShareSpan(ctx context.Context, ids []string, f *shareFlags) error {
	ids = slices.Clone(ids)
	for i, id := range ids {
		ids[i] = types.FactIDFromRef(id) // a pasted link names its fact
	}
	nomID := ""
	if len(ids) == 1 && strings.HasPrefix(ids[0], "n-") {
		nomID = ids[0]
	}
	targets, err := f.resolveTargets(ctx)
	if err != nil {
		return err
	}
	edited := ""
	if f.edit {
		body, err := showBody(ctx, ids, nomID)
		if err != nil {
			return err
		}
		trailer := []string{fmt.Sprintf("Sharing → %s", targetsLabel(targets))}
		text, aborted, err := editFactContent(body, trailer)
		if err != nil {
			return err
		}
		if aborted {
			fmt.Println("Aborted (empty buffer). Nothing shared.")
			return nil
		}
		if text != strings.TrimSpace(body) || len(ids) > 1 || nomID != "" {
			edited = text
		}
	}
	return shareTo(ctx, ids, nomID, targets, edited)
}

// showBody fetches what the user would be editing: a nomination's
// content, or the facts' bodies joined.
func showBody(ctx context.Context, ids []string, nomID string) (string, error) {
	if nomID != "" {
		v, err := shareShow(ctx, nomID)
		if err != nil {
			return "", err
		}
		// The facts' own bodies, not the preview's per-fact headers.
		var parts []string
		for _, f := range v.Facts {
			parts = append(parts, strings.TrimSpace(f.Content))
		}
		return strings.Join(parts, "\n\n---\n\n"), nil
	}
	var parts []string
	for _, id := range ids {
		v, err := shareShow(ctx, id)
		if err != nil {
			return "", err
		}
		parts = append(parts, strings.TrimSpace(v.body()))
	}
	return strings.Join(parts, "\n\n---\n\n"), nil
}

func targetsLabel(targets []string) string {
	var out []string
	for _, t := range targets {
		if t == "" {
			t = "the default target"
		}
		out = append(out, t)
	}
	return strings.Join(out, ", ")
}

// runShareDistill distills a window of facts on the server into ONE new
// fact (with the window as provenance), and shares it — the squash
// commit. --draft stops after minting; --edit reviews before sharing.
func runShareDistill(ctx context.Context, f *shareFlags) error {
	since := f.since
	if since == "" {
		since = "4h"
	}
	sinceT, err := parseTimeArg(since)
	if err != nil {
		return fmt.Errorf("invalid --since: %w", err)
	}
	if sinceT.After(time.Now()) {
		return fmt.Errorf("invalid --since: %q is in the future", since)
	}
	targets, err := f.resolveTargets(ctx)
	if err != nil {
		return err
	}
	args := map[string]any{"since": fmt.Sprintf("%ds", int(time.Since(sinceT).Seconds())+1)}
	if f.about != "" {
		args["about"] = f.about
	}
	if project := projects.GetCurrentProject(); !projects.IsDefault(project) {
		args["project"] = project
	}
	if len(targets) == 1 && targets[0] != "" {
		args["to"] = targets[0] // its never rules shape the distillation
	}
	fmt.Fprintln(os.Stderr, "Distilling…")
	var d distillResult
	if _, err := shareTool(ctx, "distill_facts", args, &d); err != nil {
		return shareErr(err)
	}
	if d.FactID == "" {
		return fmt.Errorf("no facts found since %s — widen --since", since)
	}
	if f.draft {
		fmt.Printf("Distilled %d facts into %s (private to you — nothing shared).\n", d.Sources, d.FactID)
		fmt.Printf("  share with: shmem share %s\n", d.FactID)
		return nil
	}
	edited := ""
	if f.edit {
		trailer := []string{
			fmt.Sprintf("Distilled from %d facts (provenance stays private)", d.Sources),
			"Target(s): " + targetsLabel(targets),
		}
		text, aborted, err := editFactContent(d.Content, trailer)
		if err != nil {
			return err
		}
		if aborted {
			fmt.Printf("Aborted (empty buffer). Nothing shared; the distilled fact %s stays private.\n", d.FactID)
			return nil
		}
		if text != strings.TrimSpace(d.Content) {
			edited = text
		}
	}
	if err := shareTo(ctx, []string{d.FactID}, "", targets, edited); err != nil {
		return err
	}
	if edited != "" {
		// The revision shipped; the unedited draft has no further use.
		_, _ = shareTool(ctx, "delete_memory", map[string]any{"fact_ids": []string{d.FactID}}, nil)
	}
	return nil
}

// runShareAmend is retract-and-replace: unshare the fact from every
// space it's currently in, open $EDITOR on its content, and share the
// saved revision (a new fact) to the same spaces. Append-only
// throughout — the original stays in your store, the audience sees an
// unshare followed by a share. With a write grant this also revises
// ANOTHER author's fact.
func runShareAmend(ctx context.Context, f *shareFlags) error {
	if len(f.to) > 0 {
		return fmt.Errorf("--to cannot be combined with --amend: the revision replaces the fact in every space it's in (unshare and share again to change spaces)")
	}
	f.amend = types.FactIDFromRef(f.amend) // a pasted link names its fact
	v, err := shareShow(ctx, f.amend)
	if err != nil {
		return err
	}
	if len(v.Placements) == 0 {
		if copies := amendableCopies(v); copies != "" {
			return fmt.Errorf("%s isn't shared itself; these copies of it are:\n%s", f.amend, copies)
		}
		return fmt.Errorf("%s is not currently shared anywhere — use 'shmem share %s --edit' to revise-and-share a private fact", f.amend, f.amend)
	}
	var targets []string
	for _, pl := range v.Placements {
		targets = append(targets, pl.Project)
	}
	trailer := []string{
		fmt.Sprintf("Amending %s — retracts the original and shares the saved revision", f.amend),
		"Space(s): " + strings.Join(targets, ", "),
	}
	edited, aborted, err := editFactContent(v.body(), trailer)
	if err != nil {
		return err
	}
	if aborted {
		fmt.Println("Aborted (empty buffer). Nothing retracted, nothing shared.")
		return nil
	}
	if edited == strings.TrimSpace(v.body()) {
		// A revision identical to the fact would replace it with a copy
		// of itself under a new id.
		fmt.Println("No changes. Nothing retracted, nothing shared.")
		return nil
	}
	fmt.Printf("Amending %s (retract-and-replace in %s)\n", f.amend, strings.Join(targets, ", "))
	// Replace-then-retract one space at a time, continuing past failures:
	// a space never goes without the fact, and a failure leaves at worst
	// both copies visible. The first share mints the revision from the
	// edited text; the rest share that fact.
	ids, revision := []string{f.amend}, edited
	var failures []string
	for _, target := range targets {
		args := map[string]any{"fact_ids": ids, "to": target}
		if revision != "" {
			args["edited_content"] = revision
		}
		var res shareResult
		if _, err := shareTool(ctx, "share_facts", args, &res); err != nil {
			failures = append(failures, fmt.Sprintf("%s: share of the revision failed, original left in place: %v", target, shareErr(err)))
			continue
		}
		printShareResult(res)
		if revision != "" && len(res.FactIDs) > 0 {
			ids, revision = res.FactIDs, ""
		}
		if _, err := shareTool(ctx, "unshare_facts", map[string]any{"fact_id": f.amend, "from": target, "only_this": true}, nil); err != nil {
			failures = append(failures, fmt.Sprintf("%s: revision shared but retracting the original failed: %v — finish with: shmem unshare %s --from %s", target, shareErr(err), f.amend, target))
		}
	}
	if len(failures) == 0 {
		return nil
	}
	hint := ""
	if revision == "" {
		hint = fmt.Sprintf("\n  the revision is %s; share it to a space with: shmem share %s --to <space>", ids[0], ids[0])
	} else if path, err := saveAmendDraft(edited); err == nil {
		// Nothing minted the revision: keep the edit rather than lose it.
		hint = "\n  your edit is saved in " + path
	}
	return fmt.Errorf("amend incomplete in %d of %d space(s):\n  %s%s",
		len(failures), len(targets), strings.Join(failures, "\n  "), hint)
}

// amendableCopies lists the copies of v that reached a target in its
// place (a redacted, edited or distilled fact, a narrated line), one per
// line, each with the command that amends it, or "" when there are none.
// A narrated line is one of a record's several facts, set in the place
// of the fact it narrates; a revision of it alone would ship as a
// separate fact, out of the record, so it gets no command.
func amendableCopies(v showView) string {
	var b strings.Builder
	w := tabwriter.NewWriter(&b, 0, 0, 3, ' ', 0)
	for _, l := range v.Permalinks {
		if l.FactID == v.ID {
			continue
		}
		short := l.FactID
		if len(short) > 8 {
			short = short[:8] + "…"
		}
		how := "shmem share --amend " + l.FactID
		if l.Form == sharing.ShippedNarrated {
			how = "(one line of a narrated record: --amend can't revise it alone)"
		}
		fmt.Fprintf(w, "  %s\t%s copy\t%s\t%s\n", l.Target, l.Form, short, how)
	}
	w.Flush()
	return strings.TrimRight(b.String(), "\n")
}

// saveAmendDraft keeps an amend's edited text when no share took it.
func saveAmendDraft(content string) (string, error) {
	f, err := os.CreateTemp(projects.GetShmemRoot(), "amend-*.md")
	if err != nil {
		return "", err
	}
	defer f.Close()
	if _, err := f.WriteString(content); err != nil {
		return "", err
	}
	return f.Name(), nil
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
		Use:   "show <id-or-link>",
		Short: "Inspect a fact or nomination: where it's visible (or staged), plus its full content",
		Long: `Inspects one fact or nomination: where it is visible (or staged), then its
full content. Pass a fact id, a nomination id (n-…), or a fact link
someone pasted (https://<server>/f/<id>).`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			v, err := shareShow(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			var out strings.Builder
			if v.Kind == "nomination" {
				renderNominationPreview(&out, v)
			} else {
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
func renderFactVisibility(b *strings.Builder, v showView) {
	fmt.Fprintf(b, "%q (%s)\n", v.Snippet, v.ID)
	if v.SharedBy != "" && sharedToYou(v.Placements) {
		// A fact shared to the caller from a teammate's root: theirs
		// to retract, and the space it's in is all the caller sees.
		fmt.Fprintf(b, "  shared with you by %s in %s\n", v.SharedBy, v.Placements[0].Project)
		writePermalinks(b, v)
		b.WriteString("\n" + showRule + "\n")
		writeBody(b, v.Content)
		return
	}
	if v.SharedBy != "" {
		fmt.Fprintf(b, "  shared by %s\n", v.SharedBy)
	}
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
		b.WriteString("  retract: shmem unshare " + v.ID + "\n")
	}
	writePermalinks(b, v)
	b.WriteString("\n" + showRule + "\n")
	writeBody(b, v.Content)
}

// writePermalinks lists a fact's links, one per target it reached.
func writePermalinks(b *strings.Builder, v showView) {
	for _, l := range v.Permalinks {
		if l.URL == "" {
			continue
		}
		note := ""
		if l.FactID != v.ID {
			note = " (" + l.Form + " copy)"
		}
		fmt.Fprintf(b, "  link for %s%s: %s\n", l.Target, note, l.URL)
	}
}

// sharedToYou reports whether placements describe a fact read from a
// teammate's root: one space, with no record here of who placed it.
func sharedToYou(placements []sharing.Placement) bool {
	return len(placements) == 1 && placements[0].Actor == "" && placements[0].TS.IsZero()
}

// narratedKind labels a narrated nomination. A narration can ship more
// facts than it was made from, so past one it counts both.
func narratedKind(sources, ships int) string {
	return staging.KindOf(sources, true, false, ships)
}

// renderNominationPreview renders a staged nomination: its metadata and
// next steps in the header, then the exact content sharing it would ship
// (the narrated lines, or every fact of the span as it ships). The
// header names the form and counts the facts the body lists, so the two
// agree when a redaction or a drop rule changed how many ship.
func renderNominationPreview(b *strings.Builder, v showView) {
	kind := staging.KindOf(v.SourceCount, v.Distilled, v.Redacted, len(v.Facts))
	target := v.Target
	if target == "" {
		target = "(default target at share time)"
	}
	disposition := "staged — not shared yet"
	if !v.Staged {
		disposition = "no longer staged (" + v.Status + ")"
	}
	fmt.Fprintf(b, "%q (%s)\n", v.Title, v.ID)
	fmt.Fprintf(b, "  %s · %s · rule: %s → %s\n", disposition, kind, v.Rule, target)
	if v.NarratedWhy != "" {
		fmt.Fprintf(b, "  narrated because %s\n", v.NarratedWhy)
	}
	if v.Staged {
		fmt.Fprintf(b, "  share: shmem share %s   ·   discard: shmem share discard %s\n", v.ID, v.ID)
	}
	if len(v.Dropped) > 0 {
		fmt.Fprintf(b, "  ⚠ %d fact(s) blocked by a drop rule for %s — not shown, would not ship\n", len(v.Dropped), target)
	}
	b.WriteString("\n" + showRule + "\n")
	if v.Content == "" {
		b.WriteString("(nothing would ship — every fact is blocked by a drop rule)\n")
		return
	}
	writeBody(b, v.Content)
}

func writeBody(b *strings.Builder, content string) {
	b.WriteString(content)
	if !strings.HasSuffix(content, "\n") {
		b.WriteString("\n")
	}
}

func printShareResult(res shareResult) {
	fmt.Print(shareResultHead(res))
	for _, note := range res.RedactionNotes {
		fmt.Printf("  note: %s\n", note)
	}
	if res.GrantWarning != "" {
		fmt.Printf("  note: %s\n", res.GrantWarning)
	}
}

// shareResultHead says what a share placed. Several facts ship as one
// span, titled by its first fact, so the count says so rather than
// promising a title for each.
func shareResultHead(res shareResult) string {
	n := len(res.FactIDs)
	switch n {
	case 0:
		return fmt.Sprintf("Shared nothing → %s\n", res.Target)
	case 1:
		return fmt.Sprintf("Shared 1 fact → %s\n  %q (%s)\n", res.Target, res.Snippet, res.FactIDs[0])
	}
	return fmt.Sprintf("Shared %d facts as one span → %s\n  %q (%s, and %d more)\n",
		n, res.Target, res.Snippet, res.FactIDs[0], n-1)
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
mode. Revoke with 'shmem unshare project <name>'.`,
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
		Use:   "unshare <fact-id | n-id>",
		Short: "Retract a shared fact (confirmed; the retraction is visible)",
		Long: `Retracts a shared fact from a target project. A fact shared as part of
a SPAN retracts the whole span by default — any member id names it;
--only retracts just the named fact. --from picks the space when the
fact is in several; --everywhere retracts from all of them. With write
access to a space you can retract ANOTHER author's fact; the act is
stamped with your identity in the space log. A nomination's id (n-…,
as share notices give) unshares what sharing it placed.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			factID := types.FactIDFromRef(args[0]) // a pasted link names its fact
			v, err := shareShow(ctx, factID)
			if err != nil {
				return err
			}
			if v.Kind == "nomination" {
				// A nomination id, as the share notices give: unshare
				// what sharing it placed.
				if v.SharedFact == "" {
					return fmt.Errorf("%s hasn't been shared (%s); nothing to unshare", factID, v.Status)
				}
				factID = v.SharedFact
				if v, err = shareShow(ctx, factID); err != nil {
					return err
				}
			}
			if len(v.Placements) == 0 {
				return fmt.Errorf("%s is not currently shared anywhere", factID)
			}

			var targets []string
			switch {
			case everywhere:
				for _, pl := range v.Placements {
					targets = append(targets, pl.Project)
				}
			case from != "":
				found := false
				for _, pl := range v.Placements {
					found = found || pl.Project == from
				}
				if !found {
					return fmt.Errorf("%s is not in %s", factID, from)
				}
				targets = []string{from}
			case len(v.Placements) == 1:
				targets = []string{v.Placements[0].Project}
			default:
				var spaces []string
				for _, pl := range v.Placements {
					spaces = append(spaces, pl.Project)
				}
				return fmt.Errorf("%s is in %d spaces (%s) — pick one with --from, or --everywhere",
					factID, len(spaces), strings.Join(spaces, ", "))
			}

			confirm := bufio.NewReader(os.Stdin)
			for _, target := range targets {
				if !yes {
					// A span member retracts the whole span unless --only:
					// half a story is worse than none.
					what := fmt.Sprintf("%q (%s)", v.Snippet, factID)
					if !only {
						what += " and the span it was shared with"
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
				var res unshareResult
				if _, err := shareTool(ctx, "unshare_facts", map[string]any{
					"fact_id": factID, "from": target, "only_this": only,
				}, &res); err != nil {
					return shareErr(err)
				}
				fmt.Printf("Unshared %d fact(s) from %s\n", res.Unshared, target)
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
	cmd.PersistentPreRunE = requireShareServer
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
			if err := unshareProjectEverywhere(cmd, project, group); err != nil {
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

// shareProjectEverywhere grants the group access on the server, keeping
// the local grant copy that `shmem project` displays.
func shareProjectEverywhere(cmd *cobra.Command, project, group, perm string) error {
	_, err := callRemoteTool(cmd.Context(), "share_project", map[string]any{
		"project": project, "group": group, "permission": perm,
	})
	if err == nil {
		projects.MirrorGrant(project, group, perm, getCallerUser())
	}
	return err
}

func unshareProjectEverywhere(cmd *cobra.Command, project, group string) error {
	args := map[string]any{"project": project}
	if group != "" {
		args["group"] = group
	}
	_, err := callRemoteTool(cmd.Context(), "unshare_project", args)
	if err == nil {
		projects.RemoveGrantMirror(project, group)
	}
	return err
}

// newShareLinkCmd implements `shmem share link <id>`: the links that open
// a shared fact for the people it reached, one per target. A share that
// redacted, narrated or edited the fact placed a new fact, which is the
// one each link names; a link to the original would open only for its
// owner.
func newShareLinkCmd() *cobra.Command {
	var mrkdwn bool
	var target string
	cmd := &cobra.Command{
		Use:   "link <fact-id>",
		Short: "Print links to a shared fact, one per target it reached",
		Long: `Prints the links that open a shared fact for the people it was shared
with: one per target, each naming the fact that shipped there. When a
share redacted, narrated or edited the fact, teammates hold a new fact,
not your original, so each target gets its own link.

Anyone who can see the fact opens the link in a browser on your shmem
server; an agent passes it to the share_show tool, or runs
'shmem share show <link>'.

With --to, only that target's link is printed, bare, ready to paste:
Slack, and most chat apps, turn a pasted URL into a link. --mrkdwn
prints Slack's <link|title> form instead, which only messages sent
through Slack's API (a bot, an agent's Slack tool) render; pasted into
the Slack app it shows as written.

Examples:
  shmem share link 25c87a9d-…                    # every target, with how it shipped
  shmem share link 25c87a9d-… --to eng | pbcopy  # eng's link, to paste
  shmem share link 25c87a9d-… --to eng --mrkdwn  # for a message sent through Slack's API`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			v, err := shareShow(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			if v.Kind == "nomination" {
				return fmt.Errorf("%s is a nomination; share it first (shmem share %s), then link the fact it placed", v.ID, v.ID)
			}
			var links []permalink
			for _, l := range v.Permalinks {
				if target == "" || l.Target == target {
					links = append(links, l)
				}
			}
			switch {
			case len(links) == 0 && target != "":
				return fmt.Errorf("%s hasn't reached %s; see where it is with: shmem share show %s", v.ID, target, v.ID)
			case len(links) == 0:
				return fmt.Errorf("%s isn't shared anywhere yet, so no one else could open a link to it; share it with: shmem share %s", v.ID, v.ID)
			case links[0].URL == "":
				return fmt.Errorf("your shmem server doesn't publish fact links (its operator sets SHMEM_SERVER_DOMAIN)")
			}
			out := cmd.OutOrStdout()
			for _, l := range links {
				if mrkdwn {
					// The label is what shipped there: a redacted or
					// narrated copy's own first line, never the original's.
					label := l.Snippet
					if label == "" {
						label = "shmem fact"
					}
					fmt.Fprintf(out, "<%s|%s>\n", l.URL, slackLabel(label))
					continue
				}
				if target != "" {
					fmt.Fprintln(out, l.URL) // bare, to paste or pipe
					continue
				}
				fmt.Fprintf(out, "%-20s %-10s %s\n", l.Target, l.Form, l.URL)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&mrkdwn, "mrkdwn", false, "Print each link as <link|title>, for messages sent through Slack's API (not for pasting into the Slack app)")
	cmd.Flags().StringVar(&target, "to", "", "Only the link for this target")
	return cmd
}

// slackLabel makes a fact's snippet safe as the label of a Slack mrkdwn
// link,
// where <, > and | end the link and & starts an entity.
func slackLabel(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", "|", "/", "\n", " ").Replace(s)
}
