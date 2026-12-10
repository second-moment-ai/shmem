package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/second-moment-ai/shmem/internal/distill"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/permissions"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/shareclient"
	"github.com/second-moment-ai/shmem/internal/sharing"
	"github.com/second-moment-ai/shmem/internal/staging"
	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/types"
)

// Agent sharing tools. Agents write most outcomes now; these tools let
// them nominate, distill, and share facts first-class. Tool
// DESCRIPTIONS carry the consent policy (scanning and distilling are
// always safe; sharing needs the user's explicit agreement in
// conversation or a share-mode rule) — enforcement is advisory in the
// prototype, server-side later.
//
// The tools operate on the caller's sharing workspace, the account's root
// on a server (see sharingWorkspaceFor). A local shmem-mcp relays them to
// the user's remote (see addSharingTool).

func registerSharingTools(server *mcp.Server, routingLLM llm.LLM) {
	genLLM := func() llm.LLM {
		if q, err := llm.NewScanLLMFromEnv(); err == nil {
			return q
		}
		return routingLLM
	}

	text := func(s string) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: s}}}, nil, nil
	}
	// structured is text plus a structured result, for clients (the CLI)
	// that render their own.
	structured := func(s string, v any) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: s}}, StructuredContent: v}, nil, nil
	}

	// set_sharing
	addSharingTool(server,
		&mcp.Tool{
			Name: "set_sharing",
			Description: "Turn sharing on or off for the user's account on this server. Sharing is off until the user turns it on, unless the server's operator starts every account with it on. " +
				"With it on, the sharing tools work for them here, and the server runs their share rules over the facts they store: that sends those facts to the server's LLM provider, which nominates what may be worth sharing (nominations share nothing; only the user's own share-mode rules share without asking). " +
				"Only call this when the user asks to turn sharing on or off, and tell them about the LLM provider before turning it on. Turning it off stops the scans and the tools; nothing already shared is retracted.\n\n" +
				"Args:\n    enabled: true to turn sharing on, false to turn it off\n" +
				"    if_unset: only if the account has never set it; a setting the user already chose stands (for a client carrying over the user's setting from a machine)",
		},
		func(_ context.Context, request *mcp.CallToolRequest, input struct {
			Enabled bool `json:"enabled"`
			IfUnset bool `json:"if_unset,omitempty"`
		}) (*mcp.CallToolResult, any, error) {
			scope := scopeFromRequest(request)
			res, err := setSharing(scope, callerFromRequest(request).Agent, input.Enabled, input.IfUnset)
			if err != nil {
				return nil, nil, err
			}
			msg := "Sharing is on for your account. Share rules run on this server; see share_status for your rules and nominations."
			switch {
			case !res.Changed:
				state := "off"
				if res.Enabled {
					state = "on"
				}
				msg = "Sharing is already " + state + " for your account, as you set it; left unchanged."
			case !res.Enabled:
				msg = "Sharing is off for your account. Nothing already shared was retracted, and unshare_facts still pulls it back."
			}
			return structured(msg, res)
		},
	)

	// scan_shares
	addSharingTool(server,
		&mcp.Tool{
			Name: "scan_shares",
			Description: "Run the user's share rules over recent facts, producing NOMINATIONS — spans of facts to share as-is, or distilled facts (share-mode rules share immediately: loudly, on the record). " +
				"Always safe to call: nominations share nothing, never-rules are respected, and auto-shares happen only where the user configured them. " +
				"Use at natural session ends, after completing meaningful work, or when the user asks what's worth sharing. " +
				"Relay the result to the user: offer new nominations, announce auto-shares (never ask approval for those — they already happened).\n\n" +
				"Args:\n    since: replay older memory instead — an RFC3339 time (or a YYYY-MM-DD date, read as UTC) to start from, or \"all\" for all of it. " +
				"Use when the user turns sharing on or changes their rules and asks for their history to be shared under them. " +
				"The replay runs in the background, a window at a time, under the same rules, discards and dedup as new facts; share_status shows its progress. " +
				"A replay only NOMINATES: what a share-mode rule matches is staged for the user to review, not shared, because a history is read far faster than anyone can check what it places.\n" +
				"    auto_share: with since, let share-mode rules share what the replay finds without review, as they do for new facts. Set it ONLY when the user asks for exactly that; say first that it can place many shares in minutes.",
		},
		func(_ context.Context, request *mcp.CallToolRequest, input struct {
			Since     string `json:"since,omitempty"`
			AutoShare bool   `json:"auto_share,omitempty"`
		}) (*mcp.CallToolResult, any, error) {
			ws, err := sharingWorkspaceFor(request)
			if err != nil {
				return nil, nil, err
			}
			if input.Since != "" {
				return startReplay(request, ws, input.Since, input.AutoShare)
			}
			if input.AutoShare {
				return nil, nil, fmt.Errorf("auto_share applies to a replay: pass it with since. A scan of new facts already shares what share-mode rules match")
			}
			if last := staging.LastEval(ws.Root()); time.Since(last) < manualScanInterval {
				return text(fmt.Sprintf("A share scan ran at %s; scans run at most once a minute. Its results are in share_status.", last.Local().Format("15:04:05")))
			}
			res, err := staging.ScanWith(ws.Pub, genLLM(), time.Time{}, "")
			if err != nil {
				return nil, nil, err
			}
			// staging.Scan takes the scan lock non-blocking and returns an
			// empty result if it loses it, which happens when the server's
			// sweep of this account is running. Don't report a false
			// "nothing to share": point the agent at share_status.
			if staging.Backlog(ws.Root()) {
				// More is waiting: the server's sweeps take it up.
				noteWrite(scopeFromRequest(request))
			}
			if res.Empty() && sweeps.busy(ws.Root()) {
				return text("A share scan is already running (it started automatically after recent writes). Its nominations will land shortly — call share_status in a moment to see them.")
			}
			out, _ := json.MarshalIndent(res, "", "  ")
			return text(string(out))
		},
	)

	// distill_facts
	addSharingTool(server,
		&mcp.Tool{
			Name: "distill_facts",
			Description: "Distill the user's recent captured facts into ONE new private fact carrying the window as provenance: a step-by-step record of what happened, one line per step in reported speech labeled User or Agent (what the user asked, what the agent ran and found, what the user decided). " +
				"Use when this session reached a meaningful outcome the user's team would benefit from. " +
				"Always safe: nothing is shared — the distilled fact stays private until share_facts. Show it to the user; their refinements arrive via share_facts' edited_content.\n\n" +
				"Args:\n    about: topic to focus the distillation on (optional)\n    since: time window, relative like '2h' or '1d' (default 4h)\n    project: only facts from this project (default: the current one for a local agent, else all)\n    to: the target you intend to share to — applies that project's never-rules to the distillation (optional; when omitted, every configured project's never-rules are applied, since the distilled fact could ship anywhere)",
		},
		func(_ context.Context, request *mcp.CallToolRequest, input struct {
			About   string `json:"about,omitempty"`
			Since   string `json:"since,omitempty"`
			Project string `json:"project,omitempty"`
			To      string `json:"to,omitempty"`
		}) (*mcp.CallToolResult, any, error) {
			ws, err := sharingWorkspaceFor(request)
			if err != nil {
				return nil, nil, err
			}
			sinceDur := 4 * time.Hour
			if input.Since != "" {
				if d, err := time.ParseDuration(input.Since); err == nil {
					sinceDur = d
				} else if d, err := parseRelativeDays(input.Since); err == nil {
					sinceDur = d
				}
			}
			project := input.Project
			facts, err := staging.GatherFacts(ws.DBPath(), time.Now().Add(-sinceDur), 400, project, ws.Pub.ActorUser)
			if err != nil {
				return nil, nil, err
			}
			if len(facts) == 0 {
				return text("No facts in the window — widen 'since'.")
			}
			// Never-criteria ride into the distillation as strict
			// omissions. distill_facts has no target of its own —
			// share_facts picks it afterward — so unless the caller names
			// `to`, omit anything ANY configured project forbids: the
			// distilled fact could ship to any of them, and a
			// target-scoped never-rule must not be bypassed just because
			// the target wasn't known at distill time.
			var omissions []string
			if cfg, cerr := staging.LoadRulesConfigFor(ws.Pub); cerr == nil {
				var targets []string
				if input.To != "" {
					targets = []string{input.To}
				} else {
					targets = append(targets, cfg.DefaultTarget())
					for _, p := range cfg.Projects {
						targets = append(targets, p.Project)
					}
				}
				seen := map[string]bool{}
				for _, t := range targets {
					for _, r := range cfg.NeverFor(t) {
						if !seen[r.Criteria] {
							omissions = append(omissions, r.Criteria)
							seen[r.Criteria] = true
						}
					}
				}
			}
			title, body, err := distill.Distill(genLLM(), facts, input.About, omissions)
			if err != nil {
				return nil, nil, err
			}
			content := "# " + title + "\n\n" + body
			if len(content) > MaxFactSize {
				return nil, nil, fmt.Errorf("distilled fact too large: %d bytes (max %d)", len(content), MaxFactSize)
			}
			var srcIDs []string
			for _, f := range facts {
				srcIDs = append(srcIDs, string(f.ID))
			}
			id, err := ws.Pub.MintFact(content, project, map[string]string{"distilled_from": strings.Join(srcIDs, ",")})
			if err != nil {
				return nil, nil, err
			}
			return structured(fmt.Sprintf("Distilled %d facts into %s (private to you — nothing shared).\n\n%s", len(srcIDs), id, content),
				DistillResult{FactID: string(id), Sources: len(srcIDs), Content: content})
		},
	)

	// share_facts
	addSharingTool(server,
		&mcp.Tool{
			Name: "share_facts",
			Description: "Share facts (or a nomination) into a target project — the facts JOIN the project under their own ids (memberships, not copies). ONLY call this after the user has explicitly agreed in this conversation, " +
				"OR when share_status shows a share-mode rule covers it. The share is recorded in the user's log, visible to the project's readers, and revocable with unshare_facts. " +
				"The conversation is the editor: pass the user's refined text as edited_content — a new fact is minted from it and that is what ships.\n\n" +
				"Args:\n    nomination_id: a nomination from scan_shares/share_status (n-…); OR\n    fact_ids: explicit fact ids to share as a span\n    to: target project — bare name = the user's own project (default: the nomination's pre-aimed target, else their default-target setting), owner/name = a co-writable space they hold a write grant on\n    edited_content: replacement content reflecting the user's edits (an edited span ships as one new fact)",
		},
		func(_ context.Context, request *mcp.CallToolRequest, input struct {
			NominationID  string   `json:"nomination_id,omitempty"`
			FactIDs       []string `json:"fact_ids,omitempty"`
			To            string   `json:"to,omitempty"`
			EditedContent string   `json:"edited_content,omitempty"`
		}) (*mcp.CallToolResult, any, error) {
			ws, err := sharingWorkspaceFor(request)
			if err != nil {
				return nil, nil, err
			}
			p := ws.Pub
			if input.To != "" {
				if err := projects.ShareTargetError(p.OwnTarget(input.To)); err != nil {
					return nil, nil, err
				}
			}

			ids := input.FactIDs
			preAimed := ""
			if input.NominationID != "" {
				resolved, target, err := staging.ResolveNominationID(p.Root, input.NominationID)
				if err != nil {
					return nil, nil, err
				}
				ids, preAimed = resolved, target
				// A nominated span ships its tool calls as its rule
				// says; fact ids shared directly ship as written.
				p.CollapseTools = staging.NominationCollapsesTools(p.Root, input.NominationID)
				p.ScrubPaths = true
			}
			if len(ids) == 0 {
				return nil, nil, fmt.Errorf("nothing to share: pass nomination_id or fact_ids")
			}
			// The originally-nominated ids, kept for nomination resolution:
			// an edit below replaces `ids` with a freshly minted id that no
			// pending nomination references.
			sourceIDs := append([]string(nil), ids...)

			// The conversation is the editor: edited content mints a new
			// fact and that is what ships. The original stays private.
			minted := ""
			if input.EditedContent != "" {
				if len(input.EditedContent) > MaxFactSize {
					return nil, nil, fmt.Errorf("edited_content too large: %d bytes (max %d)", len(input.EditedContent), MaxFactSize)
				}
				facts, err := p.LoadFacts(ids)
				if err != nil {
					return nil, nil, err
				}
				// An edited span ships as one new fact, the facts it was
				// written from its provenance: a minted fact (a
				// distillation, a redacted stand-in, a narrated line)
				// stands for the facts it names, which outlive it.
				var meta map[string]string
				if from := editProvenance(facts); len(ids) > 1 || facts[0].Metadata["distilled_from"] != "" {
					meta = map[string]string{"distilled_from": strings.Join(from, ",")}
				}
				newID, err := p.MintFact(input.EditedContent, facts[0].Project, meta)
				if err != nil {
					return nil, nil, err
				}
				minted = string(newID)
				ids = []string{minted}
			}

			target := input.To
			if target == "" {
				target = preAimed
			}
			if target == "" {
				if cfg, cerr := staging.LoadRulesConfigFor(p); cerr == nil {
					target = cfg.DefaultTarget()
				} else {
					target = sharing.DefaultSpace
				}
			}
			// The account's own name as owner is its own project.
			target = p.OwnTarget(target)
			if terr := projects.ShareTargetError(target); terr != nil {
				if minted != "" {
					_, _ = DeleteMemory(llm.NewMockLLM(), ws.Scope, []string{minted})
				}
				return nil, nil, terr
			}
			res, err := p.Share(ids, target)
			if err != nil {
				// A failed share must leave no residue: delete the fact we
				// minted from edited_content so an aborted share doesn't
				// orphan an unfiled fact the user never chose to keep.
				// The mint went through the sync layer, so the delete does
				// too: in hosted mode it reaches the server copy.
				if minted != "" {
					_, _ = DeleteMemory(llm.NewMockLLM(), ws.Scope, []string{minted})
				}
				return nil, nil, err
			}
			// Resolve nominations covering what was shared. The nomination
			// path resolves by its id; the explicit fact_ids path resolves
			// by the ORIGINAL source ids — not the minted id, which no
			// nomination references — mirroring the CLI.
			placed := staging.Placement{
				FactIDs: res.FactIDs, Target: res.Target,
				ActorUser: p.ActorUser, ActorAgent: p.ActorAgent,
			}
			if input.NominationID != "" {
				staging.ResolveNomination(p.Root, input.NominationID, placed)
			} else {
				for _, id := range sourceIDs {
					staging.ResolveNomination(p.Root, id, placed, target)
				}
			}
			note := ""
			if res.GrantWarning != "" {
				note = " NOTE: " + res.GrantWarning + "."
			}
			return structured(fmt.Sprintf("Shared %d fact(s) %q → %s. Retract anytime with unshare_facts.%s",
				len(res.FactIDs), res.Snippet, res.Target, note),
				ShareResult{FactIDs: res.FactIDs, Snippet: res.Snippet, Target: res.Target,
					RedactionNotes: res.RedactionNotes, GrantWarning: res.GrantWarning})
		},
	)

	// share_status
	addSharingTool(server,
		&mcp.Tool{
			Name: "share_status",
			Description: "Check the sharing setup: one entry per space the user shares into (spaces) — who can read it (people, with roster_complete false when the server couldn't be reached), the rules aimed at it, the never rules protecting it, and counts of standing shares (shared, retracted, recent within window, and per person) — plus nominations awaiting review, what share-mode rules auto-shared inside the window (auto_shared), and the share-rules configuration. " +
				"Read-only and always safe. Use before share_facts to see whether a share-mode rule covers a project, or when the user asks what's waiting to be shared or who they share with. The specific facts shared are in share_log (use its since argument for a window). " +
				"This tool returns the current parsed configuration (rules, never, projects, default_target). Schema for editing share-rules.yml: each rule has a title and criteria, plus an optional mode (share|draft — default draft) and optional target project; never-rules (global or under a project) are omission criteria; projects may set their own mode/target/never. Always preserve existing never-rules when editing. " +
				"target_warnings lists share targets the remote doesn't know (a staged nomination's aim, or a configured rule target) — sharing at those will fail; surface them to the user with the suggested spelling.",
		},
		func(_ context.Context, request *mcp.CallToolRequest, input struct{}) (*mcp.CallToolResult, any, error) {
			ws, err := ownWorkspaceFor(request)
			if err != nil {
				return nil, nil, err
			}
			sum, err := shareStatusFor(ws)
			if err != nil {
				return nil, nil, err
			}
			cfg, _ := staging.LoadRulesConfigFor(ws.Pub)
			status := map[string]any{
				"spaces":         sum.Spaces,
				"nominations":    sum.Nominations,
				"window":         sum.Window,
				"rules":          cfg.Rules,
				"never":          cfg.Never,
				"projects":       cfg.Projects,
				"default_target": cfg.DefaultTarget(),
				"auto_projects":  sum.AutoProjects,
			}
			if len(sum.AutoShared) > 0 {
				status["auto_shared"] = sum.AutoShared
			}
			if !sum.LastScan.IsZero() {
				status["last_scan"] = sum.LastScan
			}
			if sum.Replay != nil {
				status["replay"] = sum.Replay
			}
			if sum.Unreadable > 0 {
				status["unreadable"] = sum.Unreadable
				status["unreadable_at"] = sum.UnreadableAt
			}
			if sum.ScansStopped {
				status["scans_stopped"] = true
			}
			if w := targetWarnings(ws.Pub, sum.Nominations, cfg); len(w) > 0 {
				status["target_warnings"] = w
			}
			if !staging.AccountSharingEnabled(ws.Root()) {
				status["sharing_off"] = true
			}
			out, _ := json.MarshalIndent(status, "", "  ")
			return text(string(out))
		},
	)

	// discard_nomination
	addSharingTool(server,
		&mcp.Tool{
			Name: "discard_nomination",
			Description: "Discard a pending nomination the user does not want to share. Recorded privately; the same facts are never re-nominated. To clear a nomination without that lasting no (say, to have it proposed afresh under changed rules), use forget_nomination.\n\n" +
				"Args:\n    nomination_id: the nomination (n-…)",
		},
		func(_ context.Context, request *mcp.CallToolRequest, input struct {
			NominationID string `json:"nomination_id"`
		}) (*mcp.CallToolResult, any, error) {
			ws, err := ownWorkspaceFor(request)
			if err != nil {
				return nil, nil, err
			}
			if err := staging.Discard(ws.Root(), input.NominationID, ws.Pub.ActorUser, ws.Pub.ActorAgent); err != nil {
				return nil, nil, err
			}
			return text("Discarded " + input.NominationID)
		},
	)

	// retarget_nomination
	addSharingTool(server,
		&mcp.Tool{
			Name: "retarget_nomination",
			Description: "Aim a pending nomination at another target, so sharing it (share_facts with no to, or shmem share <n-id>) sends it there. " +
				"Shares nothing. Aiming it back at where it would go on its own, or passing an empty to, clears the choice. " +
				"Refused when the same facts are already nominated for that target (the error names that nomination). Recorded privately.\n\n" +
				"Args:\n    nomination_id: the nomination (n-…)\n    to: the target — bare name = the user's own project, owner/name = a space shared with them; empty = back to its own target",
		},
		func(_ context.Context, request *mcp.CallToolRequest, input struct {
			NominationID string `json:"nomination_id"`
			To           string `json:"to"`
		}) (*mcp.CallToolResult, any, error) {
			ws, err := sharingWorkspaceFor(request)
			if err != nil {
				return nil, nil, err
			}
			p := ws.Pub
			to := strings.TrimSpace(input.To)
			if to != "" {
				to = p.OwnTarget(to)
				if err := projects.ShareTargetError(to); err != nil {
					return nil, nil, err
				}
				if chk := p.TargetResolver().Check(to); chk.Status == sharing.TargetUnknown {
					return nil, nil, fmt.Errorf("unknown target %s — %s", to, chk.Hint())
				}
			}
			def := ""
			if cfg, cerr := staging.LoadRulesConfigFor(p); cerr == nil {
				def = cfg.DefaultTarget()
			}
			res, err := staging.Retarget(p.Root, input.NominationID, to, def, p.OwnTarget, p.ActorUser, p.ActorAgent)
			if err != nil {
				return nil, nil, err
			}
			msg := fmt.Sprintf("%s now shares to %s (was %s).", res.ID, res.To, res.From)
			if res.Unchanged {
				msg = fmt.Sprintf("%s already shares to %s.", res.ID, res.To)
			}
			return structured(msg, res)
		},
	)

	// forget_nomination
	addSharingTool(server,
		&mcp.Tool{
			Name:        "forget_nomination",
			Annotations: annDestructive,
			Description: "Remove nominations from the user's review list without recording a decision, so a later scan may nominate the same facts again. " +
				"Use when the user wants to clear nominations rather than turn them down: after changing their share rules, or to undo a discard. " +
				"discard_nomination is the lasting no; this is the clean slate. Shares and unshares nothing; a nomination already shared can't be forgotten. " +
				"The source facts stay in memory; the redacted or narrated facts a scan wrote for a forgotten nomination are deleted with it, unless something shared still holds them. " +
				"Forgotten nominations come back only when their facts are scanned again: scan_shares with since replays history under the current rules. " +
				"Before all, tell the user how many would go (dry_run) and get their yes.\n\n" +
				"Args:\n    nomination_ids: the nominations to forget (n-…), awaiting review or discarded\n    all: forget every nomination awaiting review, instead of naming them\n    include_discarded: with all, also forget discarded nominations, so those facts can be nominated again\n    dry_run: report what would be forgotten and change nothing",
		},
		func(_ context.Context, request *mcp.CallToolRequest, input struct {
			NominationIDs    []string `json:"nomination_ids,omitempty"`
			All              bool     `json:"all,omitempty"`
			IncludeDiscarded bool     `json:"include_discarded,omitempty"`
			DryRun           bool     `json:"dry_run,omitempty"`
		}) (*mcp.CallToolResult, any, error) {
			ws, err := ownWorkspaceFor(request)
			if err != nil {
				return nil, nil, err
			}
			res, err := staging.Forget(ws.Pub, staging.ForgetRequest{
				IDs: input.NominationIDs, All: input.All, Discarded: input.IncludeDiscarded, DryRun: input.DryRun,
			})
			if err != nil {
				return nil, nil, err
			}
			return structured(forgetMessage(res), res)
		},
	)

	// share_log
	addSharingTool(server,
		&mcp.Tool{
			Name: "share_log",
			Description: "The history of shared facts across every space the user can see (their own and ones swept from teammates): share and unshare events, newest first, each with the FULL fact id (copyable into unshare_facts — any span member retracts the whole span), the span size, the target project, the actor, and a snippet joined from the live fact (a retracted fact shows \"(retracted)\"). " +
				"Each row also names the person it belongs to (the owning account, so one person's devices read as one). " +
				"Read-only and always safe. Use when the user asks what has been shared or what changed. Optional: project (filter to one space), since (a window), include_private (add this machine's discard judgments, which never leave it).\n\n" +
				"Args:\n    project: only events from this shared project (optional)\n    since: only events after this — relative like '7d', '48h', '2w', or a date (optional)\n    include_private: include local-only discard judgments (optional)",
		},
		func(_ context.Context, request *mcp.CallToolRequest, input struct {
			Project        string `json:"project,omitempty"`
			Since          string `json:"since,omitempty"`
			IncludePrivate bool   `json:"include_private,omitempty"`
		}) (*mcp.CallToolResult, any, error) {
			ws, err := ownWorkspaceFor(request)
			if err != nil {
				return nil, nil, err
			}
			var since time.Time
			if input.Since != "" {
				t, err := parseSince(input.Since, time.Now())
				if err != nil {
					return nil, nil, err
				}
				since = t
			}
			backfillShareTitles(ws.Pub.Root)
			rows, err := ws.Pub.ShareLog(input.Project, since, input.IncludePrivate)
			if err != nil {
				return nil, nil, err
			}
			out, _ := json.MarshalIndent(map[string]any{"log": rows}, "", "  ")
			return text(string(out))
		},
	)

	// share_show
	addSharingTool(server,
		&mcp.Tool{
			Name: "share_show",
			Description: "Inspect ONE fact OR one staged nomination by id, and preview its full content. " +
				"Pass a fact id to see where it is visible right now (computed live from memberships and each project's grants — per audience-bearing space: the project, who can read it, who placed it, and when; empty = private) plus the fact's body. " +
				"For your own fact, `derived` says what it was made from (kind distilled or redacted, the source fact ids, which get_facts opens, and any since deleted); for a teammate's, including one shared to you from their space, `shared_by` names them. " +
				"Pass a NOMINATION id (n-…, from share_status or a share-update notice) to preview EXACTLY what sharing it would publish — the narrated lines, or every fact of the span as it ships (redacted or as written) — before you decide; `form` words it (\"redacted span of 3 fact(s), ships as 9 (narrated in part)\") and `ships` counts the facts listed, which can differ from `source_count`. This is how you show the user a nomination's content without touching the database. " +
				"Read-only and always safe.\n\n" +
				"Long content is paged by CHARACTER: the response carries a window of the body plus its total character count. To read further, call again with `offset` set to the returned next_offset.\n\n" +
				"Args:\n    fact_id: the fact or nomination id to inspect\n    to: for a nomination, preview sharing it to this target instead of its own (as share_facts' to would); a target the server doesn't know is refused, with the spelling it most likely meant\n    offset: first body character to return (default 0)\n    limit: max body characters to return (default 8000)",
		},
		func(_ context.Context, request *mcp.CallToolRequest, input struct {
			FactID string `json:"fact_id"`
			To     string `json:"to,omitempty"`
			Offset int    `json:"offset,omitempty"`
			Limit  int    `json:"limit,omitempty"`
		}) (*mcp.CallToolResult, any, error) {
			ws, err := ownWorkspaceFor(request)
			if err != nil {
				return nil, nil, err
			}
			out := map[string]any{}
			var body string
			if input.To != "" && !strings.HasPrefix(input.FactID, "n-") {
				return nil, nil, fmt.Errorf("to applies only to a nomination id (n-…)")
			}
			if strings.HasPrefix(input.FactID, "n-") {
				to := ""
				if input.To != "" {
					// Checked here, before anyone commits to the share,
					// rather than when share_facts fails at it.
					to = ws.Pub.OwnTarget(input.To)
					if chk := ws.Pub.TargetResolver().Check(to); chk.Status == sharing.TargetUnknown {
						return nil, nil, fmt.Errorf("target %q is unknown on the server — %s", input.To, chk.Hint())
					}
				}
				p, err := staging.PreviewNominationTo(ws.Pub, input.FactID, to)
				if err != nil {
					return nil, nil, err
				}
				if to != "" {
					out["previewed_target"] = to // what to the preview was computed for
				}
				out["kind"] = "nomination"
				out["id"] = p.ID
				out["title"] = p.Title
				out["rule"] = p.Rule
				out["target"] = p.Target
				out["status"] = p.Status
				out["staged"] = p.Status == staging.StatusStaged // false once shared/discarded
				out["distilled"] = p.Distilled
				if p.NarratedWhy != "" {
					out["narrated_why"] = p.NarratedWhy // why it ships narrated, not raw or redacted
				}
				out["redacted"] = p.Redacted
				out["source_count"] = p.SourceCount
				// What ships, in the words every list uses, counting the
				// facts below rather than the span they came from.
				out["ships"] = len(p.Facts)
				out["form"] = p.Kind()
				if len(p.Dropped) > 0 {
					out["dropped"] = p.Dropped // fact ids a drop rule would block from shipping
				}
				body = nominationBody(p.Facts)
				// The facts one by one, for a client building its own
				// edit buffer, and every id sharing it would place.
				var ids []string
				// call says whether the fact is a tool call (a subagent's
				// report included), as sharing decides it: an imported
				// file's paragraphs are tool facts too, but not calls.
				var facts []map[string]any
				for _, f := range p.Facts {
					ids = append(ids, string(f.ID))
					facts = append(facts, map[string]any{"id": string(f.ID), "content": f.Content, "source": string(f.Source),
						"call": sharing.IsToolCall(f) || types.IsSubagentReport(f)})
				}
				out["fact_ids"] = append(ids, p.Dropped...)
				out["facts"] = facts
				if fact, err := sharedFactOf(ws.Root(), input.FactID); err == nil && fact != "" {
					out["shared_fact"] = fact // what unshare_facts names
				}
			} else if v, err := ws.Pub.VisibilityOf(input.FactID); err != nil {
				// Not in the caller's root: a fact shared to them lives
				// in its sharer's, read through their grant. Only who
				// shared it is said; how it was made is the sharer's.
				f, ref, ok := sharedToCaller(routingLLM, scopeFromRequest(request), input.FactID)
				if !ok {
					return nil, nil, err
				}
				out["kind"] = "fact"
				out["id"] = string(f.ID)
				out["snippet"] = sharing.FactSnippet(f)
				out["placements"] = []sharing.Placement{{Project: ref}}
				body = f.Content
				scope := scopeFromRequest(request)
				if owner := f.Person(); owner != "" && owner != scope.User {
					name := owner
					if names := namesFor(scope); names != nil && names(owner) != "" {
						name = names(owner)
					}
					out["shared_by"] = name
				}
			} else {
				out["kind"] = "fact"
				out["id"] = v.FactID
				out["snippet"] = v.Snippet
				out["placements"] = v.Placements
				body = v.Content
				// What the fact was made from, for its owner only: the
				// ids name the owner's own facts, which nobody else can
				// open. Anyone else's fact names who shared it instead.
				if facts, ferr := ws.Pub.LoadFacts([]string{input.FactID}); ferr == nil && len(facts) == 1 {
					scope := scopeFromRequest(request)
					if owner := sharedBy(facts[0], scope.User); owner != "" {
						name := owner
						if names := namesFor(scope); names != nil && names(owner) != "" {
							name = names(owner)
						}
						out["shared_by"] = name
					} else if d := ws.Pub.DerivationOf(facts[0]); d.Kind != "" {
						d.Deleted = ws.Pub.Absent(d.SourceIDs)
						out["derived"] = d
					}
				}
			}
			window, total, hasMore, next := windowContent(body, input.Offset, input.Limit)
			out["content"] = window
			out["content_total_chars"] = total
			out["offset"] = input.Offset
			if hasMore {
				out["has_more"] = true
				out["next_offset"] = next
			}
			b, _ := json.MarshalIndent(out, "", "  ")
			return text(string(b))
		},
	)

	// unshare_facts
	addSharingTool(server,
		&mcp.Tool{
			Name: "unshare_facts",
			Description: "Retract a shared fact: its membership in the space is removed, replicas drop it on their next sync, and the retraction is visible in the shared log. " +
				"A fact shared as part of a SPAN retracts the whole span by default — pass only_this to retract just the named fact. " +
				"Use when the user wants to pull back something shared (including auto-shared facts, and — with a write grant — another author's fact in a co-writable space). " +
				"Re-sharing with changes is unshare_facts followed by share_facts with edited_content.\n\n" +
				"Args:\n    fact_id: the fact to unshare, or the id (n-…) of a nomination that was shared\n    from: target project, or 'all' for every space it's in (default all)\n    only_this: retract only this fact, not the span it was shared with\n    restage: with a nomination id, return the nomination to review once the spaces unshared from no longer hold what it placed, undoing the share decision so it can be shared again or discarded",
		},
		func(_ context.Context, request *mcp.CallToolRequest, input struct {
			FactID   string `json:"fact_id"`
			From     string `json:"from,omitempty"`
			OnlyThis bool   `json:"only_this,omitempty"`
			Restage  bool   `json:"restage,omitempty"`
		}) (*mcp.CallToolResult, any, error) {
			ws, err := ownWorkspaceFor(request)
			if err != nil {
				return nil, nil, err
			}
			nomID := ""
			if input.Restage && !strings.HasPrefix(input.FactID, "n-") {
				return nil, nil, fmt.Errorf("restage applies only to a nomination id (n-…)")
			}
			if strings.HasPrefix(input.FactID, "n-") {
				nomID = input.FactID
				fact, err := sharedFactOf(ws.Root(), input.FactID)
				if err != nil {
					return nil, nil, err
				}
				if fact == "" {
					return nil, nil, fmt.Errorf("%s hasn't been shared; nothing to unshare", input.FactID)
				}
				input.FactID = fact
			}
			p := ws.Pub
			memberships, err := p.SharesOf(input.FactID)
			if err != nil {
				return nil, nil, err
			}
			// Undoing a nomination's share from one named space: the
			// share filed its facts there even when that project is
			// shared with no one (SharesOf leaves such projects out), and
			// the undo takes them out again, so the store is as it was.
			filed := false
			if input.Restage && nomID != "" && input.From != "" && input.From != "all" {
				from := p.OwnTarget(input.From)
				if _, _, foreign := permissions.ParseProjectRef(from); !foreign && !slices.ContainsFunc(memberships, func(m store.Membership) bool { return m.Project == from }) {
					if in, err := p.PlacedIn(input.FactID, from); err != nil {
						return nil, nil, err
					} else if in {
						filed = true
						memberships = append(memberships, store.Membership{FactID: types.FactID(input.FactID), Project: from})
					}
				}
			}
			if len(memberships) == 0 {
				if input.Restage && nomID != "" {
					// Already retracted (a plain unshare, or a restage
					// that failed after its retraction): only the return
					// to review is left to do.
					if err := staging.Restage(p.Root, nomID); err != nil {
						return nil, nil, err
					}
					return structured(fmt.Sprintf("Nothing of %s is shared anywhere; it is back in review.", nomID),
						UnshareResult{Restaged: true})
				}
				return nil, nil, fmt.Errorf("%s is not currently shared anywhere", input.FactID)
			}
			input.From = p.OwnTarget(input.From)
			var targets []string
			for _, m := range memberships {
				if input.From == "" || input.From == "all" || input.From == m.Project {
					targets = append(targets, m.Project)
				}
			}
			if len(targets) == 0 {
				return nil, nil, fmt.Errorf("%s is not in %s", input.FactID, input.From)
			}
			total := 0
			var done, failed, remains []string
			var firstErr error
			for _, target := range targets {
				ids := []string{input.FactID}
				if !input.OnlyThis {
					if filed && target == p.OwnTarget(input.From) {
						ids = p.PlacedSpan(input.FactID, target)
					} else {
						ids = p.SpanOf(input.FactID, target)
					}
				}
				res, err := p.Unshare(ids, target)
				if err != nil {
					// Don't abandon the whole retraction on one target's
					// failure (e.g. an unreachable remote for a co-writable
					// space): record it, keep going, and report what
					// actually succeeded so the caller isn't told nothing
					// happened when earlier targets already did.
					failed = append(failed, fmt.Sprintf("%s (%v)", target, err))
					if firstErr == nil {
						firstErr = err
					}
					continue
				}
				total += len(res.FactIDs)
				done = append(done, target)
				remains = res.RemainsIn
			}
			if len(done) == 0 {
				return nil, nil, firstErr
			}
			note := ""
			if len(remains) > 0 && (input.From != "" && input.From != "all") {
				note = fmt.Sprintf(" NOTE: still visible in %s.", strings.Join(remains, ", "))
			}
			if len(failed) > 0 {
				note += " FAILED to unshare from: " + strings.Join(failed, "; ") + "."
			}
			restaged := false
			if input.Restage && nomID != "" {
				// Back to review only when the spaces asked for no longer
				// hold what it placed. A space the caller left alone may
				// hold the same fact through another share; that doesn't
				// keep this nomination decided.
				stillIn := len(failed) > 0
				if left, err := p.SharesOf(input.FactID); err != nil {
					stillIn = true
				} else {
					for _, m := range left {
						stillIn = stillIn || slices.Contains(targets, m.Project)
					}
				}
				if filed {
					if in, err := p.PlacedIn(input.FactID, input.From); err != nil || in {
						stillIn = true
					}
				}
				if stillIn {
					note += " The nomination stays shared: what it placed is still in a space it was unshared from."
				} else if err := staging.Restage(p.Root, nomID); err != nil {
					note += " Could not return the nomination to review: " + err.Error() + "."
				} else {
					restaged = true
					note += " " + nomID + " is back in review."
				}
			}
			return structured(fmt.Sprintf("Unshared %d fact(s) from %s. Replicas drop them on next sync; the retraction is on the record.%s",
				total, strings.Join(done, ", "), note),
				UnshareResult{Unshared: total, From: done, Failed: failed, RemainsIn: remains, Restaged: restaged})
		},
	)
}

// relayFetching is set while relayedNotice's background fetch runs.
var relayFetching atomic.Bool

// relayedNotice delivers, to a local agent with no hooks to deliver them,
// what the server's sweeps produced, on reads only. It fetches into the
// local inbox at most once a minute (see shareclient.FetchUpdates), in
// the background so a read never waits on the server; what a fetch
// brings is delivered by the next read. SHMEM_SCAN=off silences it, as
// it does the hooks.
func relayedNotice() string {
	if !localSyncEnabled.Load() || os.Getenv("SHMEM_SCAN") == "off" {
		return ""
	}
	if shareclient.FetchDue() && relayFetching.CompareAndSwap(false, true) {
		go func() {
			defer relayFetching.Store(false)
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			_ = shareclient.FetchUpdates(ctx, shareclient.Call)
		}()
	}
	in := shareclient.TakeInbox()
	if in.Empty() {
		return ""
	}
	toItems := func(us []shareclient.Update) []staging.Item {
		var out []staging.Item
		for _, u := range us {
			it := staging.Item{ID: u.ID, Title: u.Title, Target: u.Target, Note: u.Note, SourceIDs: make([]string, u.Facts),
				Form: u.Form, ShipIDs: make([]string, u.Ships)}
			if u.Distilled && u.Form == "" {
				it.DistilledID = u.ID // an older server: narrated, count unknown
			}
			out = append(out, it)
		}
		return out
	}
	var parts []string
	if len(in.Notices) > 0 {
		parts = append(parts, "[shmem: NOTICE for the user (tell them at a natural pause): "+strings.Join(in.Notices, " ")+"]")
	}
	if n := shareUpdatesNotice(staging.Delta{AutoShared: toItems(in.AutoShared), Drafts: toItems(in.Drafts)}); n != "" {
		parts = append(parts, n)
	}
	return "\n\n" + strings.Join(parts, "\n")
}

// sharedToCaller finds a fact another account shared to scope's user:
// the first of the caller's shared projects holding id, read as get_facts
// reads it (fenced to the project, audience metadata only). ok is false
// when no grant reaches it.
func sharedToCaller(l llm.LLM, scope RequestScope, id string) (f types.Fact, ref string, ok bool) {
	if scope.User == "" || !types.ValidFactID(id) {
		return types.Fact{}, "", false
	}
	grants, _, err := sharedProjectGrantsFor(scope.User)
	if err != nil {
		return types.Fact{}, "", false
	}
	seen := map[string]bool{}
	for _, g := range grants {
		if seen[g.Ref] {
			continue
		}
		seen[g.Ref] = true
		s := scope
		s.Project = g.Ref
		if checkPermission(&s, permissions.PermRead) != nil {
			continue
		}
		got, err := GetFactsSrv(l, s, []string{id})
		if err == nil && len(got.Facts) == 1 {
			return got.Facts[0], g.Ref, true
		}
	}
	return types.Fact{}, "", false
}

// sharedBy names the owner of a fact in account's root that isn't
// account's own — a teammate's fact shared or written into it — and
// returns "" for account's own. On the server owner_user comes from the
// writer's credentials, and a replica marker means another root's fact.
func sharedBy(f types.Fact, account string) string {
	switch f.Metadata[store.ViaKey] {
	case store.ViaWire, store.ViaSweep:
		if p := f.Person(); p != account {
			return p
		}
		return ""
	}
	if f.OwnerUser != "" && f.OwnerUser != account {
		return f.OwnerUser
	}
	return ""
}

// DistillResult is distill_facts' structured result.
type DistillResult struct {
	FactID  string `json:"fact_id"`
	Sources int    `json:"sources"`
	Content string `json:"content"`
}

// ShareResult is share_facts' structured result.
type ShareResult struct {
	FactIDs        []string `json:"fact_ids"`
	Snippet        string   `json:"snippet"`
	Target         string   `json:"target"`
	RedactionNotes []string `json:"redaction_notes,omitempty"`
	GrantWarning   string   `json:"grant_warning,omitempty"`
}

// UnshareResult is unshare_facts' structured result.
type UnshareResult struct {
	Unshared  int      `json:"unshared"`
	From      []string `json:"from"`
	Failed    []string `json:"failed,omitempty"`
	RemainsIn []string `json:"remains_in,omitempty"`
	// Restaged: the nomination unshared is back in review (restage).
	Restaged bool `json:"restaged,omitempty"`
}

// draftNotice appends a notice to an account's memory tool results: with
// deliver, what the server's sweeps produced since the account last
// heard (see takeShareUpdates); else, or when there is nothing new, a
// count of the nominations waiting — the hookless surface for the scan
// pipeline.
// Silent when sharing is off, and gated on the staging store existing so
// the hot read path never pays sql.Open + schema-migration cost for a
// root with no nominations.
func draftNotice(scope RequestScope, deliver bool) string {
	if scope.User == "" {
		if deliver {
			return relayedNotice()
		}
		return ""
	}
	if staging.SharingDisabled() {
		return ""
	}
	root := accountRoot(scope)
	if root == "" || !staging.AccountSharingEnabled(root) {
		return ""
	}
	if _, err := os.Stat(staging.Path(root)); err != nil {
		return "" // no staging store yet: nothing pending by definition
	}
	// The server's sweeps run unseen, so what they produced since the
	// account last heard is delivered here, once — on reads only: a
	// write may be a client's sync push, whose result no agent sees.
	if deliver {
		if d := takeShareUpdates(root); !d.Empty() {
			return "\n\n" + shareUpdatesNotice(d)
		}
	}
	ib, err := staging.Open(root)
	if err != nil {
		return ""
	}
	n, _ := ib.StagedCount()
	ib.Close()
	if n == 0 {
		return ""
	}
	plural := "s"
	if n == 1 {
		plural = ""
	}
	return fmt.Sprintf("\n\n[shmem: %d share nomination%s pending — see share_status, preview one with share_show <n-id>]", n, plural)
}

// newTargetResolver is swapped in tests; the default consults the
// configured remote's shared-project listing.
var newTargetResolver = sharing.NewTargetResolver

// targetWarnings reports the sharing-workspace targets the remote
// doesn't know: staged nomination aims (copied from rules at scan time,
// so a rule fix doesn't heal them) and configured rule targets. Empty
// when everything resolves — and when the listing is unavailable:
// unverifiable stays silent, the server is the authority. The listing
// is fetched at most once, and only when a foreign target is present.
func targetWarnings(pub sharing.Publisher, pending []staging.Item, cfg staging.RulesConfig) []string {
	resolver := newTargetResolver()
	if pub.Host != nil {
		resolver = pub.TargetResolver()
	}
	// A target naming the account itself as owner is its own project,
	// which needs no listing to be known.
	cfg = cfg.OwnTargets(pub.OwnTarget)
	var out []string
	seen := map[string]bool{}
	add := func(msg string) {
		if !seen[msg] {
			seen[msg] = true
			out = append(out, msg)
		}
	}
	for _, it := range pending {
		aim := it.Aim()
		if aim == "" {
			continue
		}
		if chk := resolver.Check(pub.OwnTarget(aim)); chk.Status == sharing.TargetUnknown {
			add(fmt.Sprintf("nomination %s aims at %q, which the remote doesn't know (%s) — share it with an explicit 'to'",
				it.ID, aim, chk.Hint()))
		}
	}
	for _, rt := range cfg.Targets() {
		if chk := resolver.Check(rt.Target); chk.Status == sharing.TargetUnknown {
			add(fmt.Sprintf("%s aims at %q, which the remote doesn't know (%s) — fix share-rules.yml",
				rt.Where, rt.Target, chk.Hint()))
		}
	}
	for _, w := range cfg.Warnings() {
		add(w)
	}
	return out
}

// noteWrite tells the server's sweeper that an account wrote to its
// root (see sweeper). A local write needs nothing: in hosted mode it
// reaches the remote, which scans it there.
// startReplay is scan_shares with since: it records the replay and
// starts its workers (see replayRunner), since a history takes far
// longer than one tool call. The replay only nominates unless autoShare
// is set (see staging.ReplayState).
func startReplay(request *mcp.CallToolRequest, ws sharingWorkspace, since string, autoShare bool) (*mcp.CallToolResult, any, error) {
	if sweepsOff() {
		return nil, nil, fmt.Errorf("this server runs no background share scans (SHMEM_SCAN=off), so it can't replay history")
	}
	if scopeFromRequest(request).Root == "" {
		// Replays run only for accounts with a root of their own (see
		// replayRunner.ensure), like the sweeps.
		return nil, nil, fmt.Errorf("this account has no sharing workspace of its own on the server, so its history can't be replayed in the background")
	}
	var from time.Time
	if since != "all" {
		t, err := parseReplaySince(since)
		if err != nil {
			return nil, nil, err
		}
		from = t
	}
	r, err := staging.StartReplay(ws.Root(), ws.DBPath(), from, replayWorkers()*replaySegmentsPerWorker, autoShare)
	if err != nil {
		return nil, nil, err
	}
	replays.ensure(scopeFromRequest(request))
	start := "the earliest memory"
	if !from.IsZero() {
		start = from.UTC().Format(time.RFC3339)
	}
	mode := "It only nominates: what a share-mode rule matches is staged for review, not shared (pass auto_share to share it without review). " +
		"Nominations land as each window finishes"
	if r.AutoShare {
		mode = "It auto-shares: what a share-mode rule matches is shared without review. Nominations and auto-shares land as each window finishes"
	}
	msg := fmt.Sprintf("Replaying memory from %s up to %s under the current share rules, in the background, a window at a time. "+
		"%s; share_status shows how far it has got.",
		start, r.Until.UTC().Format(time.RFC3339), mode)
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: msg}}, StructuredContent: r}, nil, nil
}

// parseReplaySince reads scan_shares' since: an RFC3339 time, or a bare
// date, read as midnight UTC. The CLI sends the user's own midnight as
// RFC3339; the server's zone is no guide to the caller's.
func parseReplaySince(s string) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t, nil
	}
	if t, err := time.Parse("2006-01-02", s); err == nil {
		return t, nil
	}
	return time.Time{}, fmt.Errorf("since %q: want a date (YYYY-MM-DD), an RFC3339 time, or \"all\"", s)
}

func noteWrite(scope RequestScope) {
	sweeps.markDirty(scope)
}

// nominationBody renders a nomination's fact(s) as one previewable body:
// a distilled nomination is its single fact's content; a span is each
// fact with a header, matching the CLI's `share show` layout.
func nominationBody(facts []types.Fact) string {
	if len(facts) == 1 {
		return facts[0].Content
	}
	var b strings.Builder
	for i, f := range facts {
		fmt.Fprintf(&b, "── fact %d/%d (%s) ──\n%s", i+1, len(facts), f.ID, f.Content)
		if !strings.HasSuffix(f.Content, "\n") {
			b.WriteString("\n")
		}
		if i < len(facts)-1 {
			b.WriteString("\n")
		}
	}
	return b.String()
}

// defaultPreviewChars bounds a single share_show body window.
const defaultPreviewChars = 8000

// windowContent returns the character window [offset, offset+limit) of s,
// its total character (rune) count, and whether more remains — the paging
// primitive that keeps a long body from flooding the agent's context.
// Bounding by CHARACTERS (not lines) means a few very long lines — minified
// JSON, base64 — can't dump the whole fact in one response, and clamping
// limit to what's left prevents an out-of-range value from overflowing the
// slice bounds (which would panic and, with no recover on tool handlers,
// take down the shmem-mcp process).
func windowContent(s string, offset, limit int) (window string, total int, hasMore bool, next int) {
	runes := []rune(s)
	total = len(runes)
	if limit <= 0 {
		limit = defaultPreviewChars
	}
	if offset < 0 {
		offset = 0
	}
	if offset > total {
		offset = total
	}
	if limit > total-offset {
		limit = total - offset
	}
	end := offset + limit
	return string(runes[offset:end]), total, end < total, end
}

// parseRelativeDays handles '1d'/'2w' style windows time.ParseDuration
// rejects.
// parseSince resolves a since argument: a relative window ("48h", "7d",
// "2w") back from now, or an absolute date/time.
func parseSince(s string, now time.Time) (time.Time, error) {
	if d, err := time.ParseDuration(s); err == nil {
		return now.Add(-d), nil
	}
	if d, err := parseRelativeDays(s); err == nil {
		return now.Add(-d), nil
	}
	for _, layout := range []string{time.RFC3339, "2006-01-02T15:04:05", "2006-01-02 15:04", "2006-01-02"} {
		if t, err := time.ParseInLocation(layout, s, time.Local); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("invalid since %q (use a window like 7d, 48h, 2w, or a date)", s)
}

func parseRelativeDays(s string) (time.Duration, error) {
	if len(s) < 2 {
		return 0, fmt.Errorf("bad duration %q", s)
	}
	var n int
	if _, err := fmt.Sscanf(s[:len(s)-1], "%d", &n); err != nil || n <= 0 {
		return 0, fmt.Errorf("bad duration %q", s)
	}
	switch s[len(s)-1] {
	case 'd':
		return time.Duration(n) * 24 * time.Hour, nil
	case 'w':
		return time.Duration(n) * 7 * 24 * time.Hour, nil
	}
	return 0, fmt.Errorf("bad duration %q", s)
}

// sharedFactOf names the fact a shared nomination placed, the one
// unshare_facts retracts: as recorded, else (a share recorded before
// placements were) its distilled fact, else the head of its span
// (unsharing a span member retracts the span). "" while the nomination
// hasn't been shared.
func sharedFactOf(root, nominationID string) (string, error) {
	ib, err := staging.Open(root)
	if err != nil {
		return "", err
	}
	defer ib.Close()
	it, err := ib.Get(nominationID)
	if err != nil {
		return "", err
	}
	switch {
	case it.Status != staging.StatusShared && it.Status != staging.StatusAutoShared:
		return "", nil
	case it.PlacedID != "":
		return it.PlacedID, nil
	case it.DistilledID != "":
		return it.DistilledID, nil
	case len(it.SourceIDs) > 0:
		return it.SourceIDs[0], nil
	}
	return "", nil
}

// editProvenance is the facts an edit of facts was written from: each
// fact's own distilled_from when it was minted from others, else the
// fact itself, in order, each once.
func editProvenance(facts []types.Fact) []string {
	var out []string
	seen := map[string]bool{}
	add := func(id string) {
		if id = strings.TrimSpace(id); id != "" && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	for _, f := range facts {
		if df := f.Metadata["distilled_from"]; df != "" {
			for _, id := range strings.Split(df, ",") {
				add(id)
			}
			continue
		}
		add(string(f.ID))
	}
	return out
}

// forgetMessage words forget_nomination's result.
func forgetMessage(res staging.ForgetResult) string {
	n := len(res.Forgotten)
	if n == 0 {
		return "No nominations to forget."
	}
	verb := "Forgot"
	if res.DryRun {
		verb = "Would forget"
	}
	msg := fmt.Sprintf("%s %d nomination(s)", verb, n)
	if n == 1 {
		msg = fmt.Sprintf("%s %s", verb, res.Forgotten[0].ID)
	}
	if res.MintedDeleted > 0 {
		msg += fmt.Sprintf(", with %d fact(s) written for sharing them", res.MintedDeleted)
	}
	msg += "."
	if res.MintedKept > 0 {
		msg += fmt.Sprintf(" %d such fact(s) stay: something shared or another nomination still uses them.", res.MintedKept)
	}
	if !res.DryRun {
		msg += " Nothing was shared or unshared. A scan may nominate these facts again when it reads them: scan_shares with since replays history."
	}
	if res.Warning != "" {
		msg += " Warning: " + res.Warning
	}
	return msg
}

// shareTitlesBackfilled holds the roots whose older nomination shares
// this process has already titled (staging.BackfillShareTitles).
var shareTitlesBackfilled sync.Map

// backfillShareTitles titles a root's older nomination shares in its
// private ledger, once per root per process, before its share log is
// read. Best effort: a failure costs only titles, so it is retried on
// the next read rather than failing this one.
func backfillShareTitles(root string) {
	if _, done := shareTitlesBackfilled.Load(root); done {
		return
	}
	if _, err := staging.BackfillShareTitles(root); err == nil {
		shareTitlesBackfilled.Store(root, true)
	}
}
