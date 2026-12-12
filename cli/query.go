package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/second-moment-ai/shmem/internal/caller"
	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/telemetry"
	"github.com/second-moment-ai/shmem/internal/types"
	"github.com/second-moment-ai/shmem/internal/usage"
	"github.com/second-moment-ai/shmem/internal/usagerec"
)

func newQueryCmd() *cobra.Command {
	var source string
	var limit int
	var full bool
	var ids bool
	var jsonOut bool
	var project string
	var here, global, mine, sharedOnly, privateOnly bool
	var since string
	var before string
	var metaFlags []string

	cmd := &cobra.Command{
		Use:   "query <search terms>",
		Short: "Search facts using multi-index retrieval",
		Long: `Search memory using keyword IDF, temporal recency, and semantic scoring.
Returns timestamped facts ranked by relevance.

When you run query from inside a project directory (one with a
.shmem/project marker in the cwd walkup), results default to that
project's facts plus the facts in shared spaces you've joined and
teammates' facts in your own projects you've shared. If that
has zero matches, query auto-broadens
to all projects and notes that on stderr.

Scoping flags (compose along orthogonal axes — project, ownership, scope):
  --project NAME    only facts tagged with this project
  --here            scope to the cwd-walked project alone: no shared
                    spaces, and no auto-broaden if empty
  --global          opt out of the auto-default; search every project
                    (also enabled by SHMEM_DEFAULT_PROJECT=ALL)
  --mine            only facts the calling user authored
  --shared          only shared facts
  --private         only private facts (default mix is private + shared)

Other filters:
  --since/--before  time bounds (RFC3339 or relative: 1h, 7d, 2w)
  --source          filter by origin (user, llm, tool)
  --ids             output bare fact IDs for piping to shmem delete (the
                    implicit scope then leaves out shared spaces)`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			query := strings.Join(args, " ")
			scope := scopingFlags{
				Project: project,
				Here:    here,
				Global:  global,
				Mine:    mine,
				Shared:  sharedOnly,
				Private: privateOnly,
				// --ids feeds `shmem delete --stdin`, which retracts a
				// fact from every space the caller can write. Keep that
				// stream to the project's own facts so a purge never
				// reaches teammates' replicas unasked.
				NoSpaces: ids,
			}
			if err := scope.validate(); err != nil {
				return err
			}
			meta, err := parseMetaFlags(metaFlags)
			if err != nil {
				return err
			}
			scope.Meta = meta

			dbPath := resolveQueryDBPath()

			routingLLM := getLLM()
			memDB, err := db.Open(dbPath, routingLLM, nil)
			if err != nil {
				return fmt.Errorf("open MemoryDB: %w", err)
			}
			defer memDB.Close()

			// Hosted-mode pull-on-read (see cli/ask.go for the
			// full rationale). Pulls other-machine writes into the
			// local DB before answering; failure is silent.
			pullIfHosted(memDB)
			// Membership sets power --project/--shared/--private under
			// the memberships model (mirrors cli/ask.go).
			scope.LoadSets(memDB.Store)

			// Activity logging via defer: every reach for `shmem query`
			// gets logged regardless of outcome. status upgrades along
			// the success path; if Recall errors we tag "failed". Same
			// pattern as cli/ask.go — pre-fix this only fired on
			// success, which dropped ~73% of real reaches.
			status := "attempted"
			callerUser := os.Getenv("SHMEM_CALLER_USER")
			callerAgent := caller.Agent()
			rec := newCLIRead(usage.KindRecall, strings.Join(args, " "), callerUser, callerAgent)
			defer func() {
				_ = memDB.Store.LogRead("recall", status, callerUser, callerAgent, finishCLIRead(rec))
				if status == "succeeded" {
					telemetry.Activation(telemetry.MilestoneFirstRead)
				}
			}()

			// Parse time filters
			var recallOpts []db.RecallOptions
			if since != "" || before != "" || !scope.Meta.IsZero() {
				opts := db.RecallOptions{Meta: scope.Meta}
				if since != "" {
					t, err := parseTimeArg(since)
					if err != nil {
						return err
					}
					opts.Since = t
				}
				if before != "" {
					t, err := parseTimeArg(before)
					if err != nil {
						return err
					}
					opts.Before = t
				}
				recallOpts = append(recallOpts, opts)
			}

			// Over-fetch from Recall when post-retrieval filters are active,
			// since each filter can drop the result count. 10x covers
			// realistic combinations of --project / --mine / --shared etc.
			// hasAnyEffective accounts for the auto-default project too —
			// we'd otherwise under-fetch in the common "in a project, no
			// explicit flags" case.
			recallLimit := limit
			if source != "" || scope.hasAnyEffective() {
				recallLimit = limit * 10
			}

			retrievalStart := time.Now()
			result, err := memDB.Recall(query, recallLimit, 0, recallOpts...)
			if rec != nil {
				rec.RetrievalMs = usage.Ms(time.Since(retrievalStart).Milliseconds())
			}
			if err != nil {
				status = "failed"
				return fmt.Errorf("query: %w", err)
			}
			// Note: status upgraded to "succeeded" / "no_facts" below
			// after the filter/broaden pass runs, so the activity tag
			// reflects what the user actually saw, not just whether
			// Recall returned.

			// Post-retrieval filters. Scoping flags compose along three
			// orthogonal axes (project, ownership, scope); --source is a
			// fourth, kept separate because it's a write-time origin
			// distinction rather than a sharing/access concern.
			applySourceFilter := func(in []types.Fact) []types.Fact {
				if source == "" {
					return in
				}
				sourceFilter := types.ParseSource(source)
				out := make([]types.Fact, 0, len(in))
				for _, f := range in {
					if f.Source == sourceFilter {
						out = append(out, f)
					}
				}
				return out
			}
			facts := applySourceFilter(scope.apply(result.Facts))

			// Private-project exclusion: when a project is marked private and
			// the active project is NOT that private project, drop its facts
			// so they don't leak into unrelated project contexts via auto-broaden.
			privateProjects := projects.PrivateProjectNames()
			applyPrivateExclusion := func(in []types.Fact) []types.Fact {
				if len(privateProjects) == 0 {
					return in
				}
				effectiveProj := scope.effectiveProject()
				excluded := make(map[string]bool, len(privateProjects))
				for _, p := range privateProjects {
					if p != effectiveProj { // private exclusion skipped when the active project IS the private one
						excluded[p] = true
					}
				}
				if len(excluded) == 0 {
					return in
				}
				out := make([]types.Fact, 0, len(in))
				for _, f := range in {
					if !excluded[f.Project] {
						out = append(out, f)
					}
				}
				return out
			}
			facts = applyPrivateExclusion(facts)

			// Auto-broaden: if the user didn't explicitly choose a project
			// scope, we filtered to the cwd-walked project. If nothing kept
			// is from the project itself (only account-wide memory, or
			// nothing), re-apply with the project filter dropped and note it.
			broadenedFrom := ""
			if scope.shouldBroaden(facts) {
				broadenedFrom = scope.defaultProject()
				scope.Global = true
				facts = applyPrivateExclusion(applySourceFilter(scope.apply(result.Facts)))
			}

			if len(facts) > limit {
				facts = facts[:limit]
			}
			if rec != nil {
				rec.Project = scope.effectiveProject()
				usagerec.Recall(rec, facts)
			}

			if broadenedFrom != "" && !ids {
				fmt.Fprintf(os.Stderr, "(no facts in project=%s — broadened to all projects)\n\n", broadenedFrom)
			}

			if len(facts) == 0 {
				status = "no_facts"
				if !ids {
					fmt.Println("No matches found.")
					// Distinguish "your query matched nothing" from "this
					// store is empty because your data never migrated".
					// Only the latter gets a hint, so a normal miss on a
					// populated store stays quiet.
					if n, lenErr := memDB.Len(); lenErr == nil {
						printLegacyMigrationHint(os.Stderr, n)
					}
				}
				return nil
			}
			status = "succeeded"

			// Per-fact retrieval telemetry. One row per fact the user
			// actually saw (post-filter, post-limit). Best-effort —
			// must not break the user's read on failure.
			{
				retIDs := make([]string, 0, len(facts))
				for _, f := range facts {
					retIDs = append(retIDs, string(f.ID))
				}
				_ = memDB.Store.LogReadRetrievals("recall", retIDs, query, callerUser, callerAgent, rec)
			}

			// --ids mode: output bare fact IDs for piping
			if ids {
				for _, f := range facts {
					fmt.Println(f.ID)
				}
				return nil
			}

			// --json mode: emit facts WITH metadata, one object per line (NDJSON).
			// Surfaces provenance (type, url, state, ...) that the plain text
			// format drops — the raw-query analog of the QA metadata surfacing.
			if jsonOut {
				enc := json.NewEncoder(os.Stdout)
				for _, f := range facts {
					_ = enc.Encode(map[string]any{
						"id":        string(f.ID),
						"source":    string(f.Source),
						"timestamp": f.Timestamp.Format(time.RFC3339),
						"content":   f.Content,
						"metadata":  f.Metadata,
					})
				}
				return nil
			}

			for _, f := range facts {
				content := f.Content
				if !full && len(content) > 100 {
					content = content[:97] + "..."
				}
				ts := f.Timestamp.Format("2006-01-02 15:04")
				fmt.Printf("[%s] (%s, %s)  %s\n", f.ID, f.Source, ts, content)
			}

			fmt.Printf("\n%d result", len(facts))
			if len(facts) != 1 {
				fmt.Print("s")
			}
			fmt.Println()

			return nil
		},
	}

	cmd.Flags().StringVarP(&source, "source", "s", "", "Filter by fact source (user, llm, tool)")
	cmd.Flags().IntVarP(&limit, "limit", "n", 20, "Max results to show")
	cmd.Flags().BoolVar(&full, "full", false, "Show full fact content")
	cmd.Flags().BoolVar(&ids, "ids", false, "Output only fact IDs (for piping to shmem delete)")
	cmd.Flags().BoolVar(&jsonOut, "json", false, "Output facts as NDJSON including metadata/provenance (one object per line)")
	cmd.Flags().StringVarP(&project, "project", "p", "", "Restrict to this project tag")
	cmd.Flags().BoolVar(&here, "here", false, "Restrict to the cwd-walked project alone (no shared spaces; disables auto-broaden)")
	cmd.Flags().BoolVar(&global, "global", false, "Search every project (opt out of the auto-default current-project scope)")
	cmd.Flags().BoolVar(&mine, "mine", false, "Restrict to facts the calling user authored (uses SHMEM_CALLER_USER)")
	cmd.Flags().BoolVar(&sharedOnly, "shared", false, "Restrict to shared facts only")
	cmd.Flags().BoolVar(&privateOnly, "private", false, "Restrict to private facts only")
	cmd.Flags().StringVar(&since, "since", "", "Only include facts after this time (RFC3339 or relative: 1h, 7d, 2w)")
	cmd.Flags().StringVar(&before, "before", "", "Only include facts before this time (RFC3339 or relative: 1h, 7d, 2w)")
	cmd.Flags().StringArrayVar(&metaFlags, "meta", nil, metaFlagHelp)

	return cmd
}

// resolveQueryDBPath returns the DB to query against. In the unified model,
// reads always target the unified DB; the --project flag (when set) is
// applied as a post-retrieval filter on the Project tag, not by switching
// DB paths. SHMEM_DB_PATH override remains the escape hatch for power
// users aiming at a specific DB (legacy per-project, custom location).
func resolveQueryDBPath() string {
	return projects.GetActiveDBPath()
}

var relTimeArgRe = regexp.MustCompile(`^(\d+)\s*(m|min|minutes?|h|hours?|d|days?|w|weeks?)$`)

func parseTimeArg(s string) (time.Time, error) {
	for _, layout := range []string{
		time.RFC3339,
		"2006/01/02 15:04", "2006/01/02",
		"2006-01-02T15:04:05", "2006-01-02 15:04", "2006-01-02",
	} {
		if t, err := time.Parse(layout, s); err == nil {
			return t, nil
		}
	}

	m := relTimeArgRe.FindStringSubmatch(strings.TrimSpace(strings.ToLower(s)))
	if m != nil {
		n, _ := strconv.Atoi(m[1])
		var d time.Duration
		switch m[2][0] {
		case 'm':
			d = time.Duration(n) * time.Minute
		case 'h':
			d = time.Duration(n) * time.Hour
		case 'd':
			d = time.Duration(n) * 24 * time.Hour
		case 'w':
			d = time.Duration(n) * 7 * 24 * time.Hour
		}
		return time.Now().Add(-d), nil
	}

	return time.Time{}, fmt.Errorf("cannot parse time %q (use RFC3339 or relative like 1h, 7d, 2w)", s)
}
