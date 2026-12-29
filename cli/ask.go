package cli

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/second-moment-ai/shmem/internal/caller"
	"github.com/second-moment-ai/shmem/internal/config"
	"github.com/second-moment-ai/shmem/internal/dashboard"
	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/qa"
	"github.com/second-moment-ai/shmem/internal/qasetup"
	"github.com/second-moment-ai/shmem/internal/remotedb"
	"github.com/second-moment-ai/shmem/internal/telemetry"
	"github.com/second-moment-ai/shmem/internal/timearg"
	"github.com/second-moment-ai/shmem/internal/types"
	"github.com/second-moment-ai/shmem/internal/usage"
	"github.com/second-moment-ai/shmem/internal/usagerec"
)

func newAskCmd() *cobra.Command {
	var treePath string
	var maxFacts int
	var nowOverride string
	var sinceFlag string
	var project string
	var here, global, mine, sharedOnly, privateOnly bool
	var metaFlags []string
	var jsonOut bool

	cmd := &cobra.Command{
		Use:   "ask <question>",
		Short: "Ask a question and get a grounded answer from memory",
		Long: `Runs the QA pipeline: retrieves relevant facts, formats them with
timestamps and session structure, and generates a synthesized answer.

When you run ask from inside a project directory (one with a
.shmem/project marker in the cwd walkup), retrieval defaults to that
project's facts plus the facts in shared spaces you've joined and
teammates' facts in your own projects you've shared. If that
has zero matches, ask auto-broadens
to all projects and notes that on stderr before answering.

Scoping flags (compose along orthogonal axes — project, ownership, scope):
  --project NAME    only consider facts tagged with this project
  --here            scope to the cwd-walked project alone: no shared
                    spaces, and no auto-broaden if empty
  --global          opt out of the auto-default; search every project
                    (also enabled by SHMEM_DEFAULT_PROJECT=ALL)
  --mine            only facts the calling user authored
  --shared          only shared facts
  --private         only private facts (default mix is private + shared)

The answer cites the facts it draws on with markers like [1], and a
Sources block after it lists each cited fact: a short title, when it was
written, its project and repo (or who shared it, for a teammate's fact),
and its id prefix. --json prints the answer with a citations array
instead.

The answer is written by the LLM you chose with ` + "`shmem install --provider`" + `
or, when you chose none, by the server you are signed in to if it answers
for its accounts, with no API key of yours. Otherwise by an LLM found on
this machine: an API key, a signed-in agent CLI (Claude Code or Codex) or a
local Ollama model. With none of these, ask says how to set one up.

The server searches the memory in your account and what teammates shared
with you. A project you keep off your account is answered about here, and
--since, --mine, --shared, --private and --tree need an LLM on this machine.`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			question := strings.Join(args, " ")
			scope := scopingFlags{
				Project: project,
				Here:    here,
				Global:  global,
				Mine:    mine,
				Shared:  sharedOnly,
				Private: privateOnly,
			}
			if err := scope.validate(); err != nil {
				return err
			}
			meta, err := parseMetaFlags(metaFlags)
			if err != nil {
				return err
			}
			scope.Meta = meta

			// Resolve path. Unified-memory model: reads target the unified DB
			// at ~/.shmem/db by default; --tree (or SHMEM_DB_PATH) override
			// is preserved for power users aiming at any specific DB.
			dbPath := treePath
			if dbPath == "" {
				dbPath = projects.GetActiveDBPath()
			}

			// Parse --now and --since up front, so a bad value fails
			// before any DB work on every path. A --since window counts
			// back from --now when one is given.
			var askNow time.Time
			if nowOverride != "" {
				if askNow, err = parseTimeArg(nowOverride); err != nil {
					return fmt.Errorf("invalid --now: %w", err)
				}
			}
			var sinceCutoff time.Time
			if sinceFlag != "" {
				clock := askNow
				if clock.IsZero() {
					clock = time.Now()
				}
				if sinceCutoff, err = timearg.Parse(sinceFlag, clock, time.Local); err != nil {
					return fmt.Errorf("invalid --since: %w", err)
				}
			}

			// Open DB with routing LLM. When the account answers, or nothing
			// can, there is nothing to route with either; skip building one
			// so the no-LLM note isn't preceded by a routing-fallback warning.
			who, why := askAnswerer(&scope, sinceFlag != "", !isActiveDBPath(dbPath))
			if who == qasetup.Nobody && adoptQAProvider() {
				who = qasetup.Local
			}
			qaAvailable := who == qasetup.Local
			var routingLLM llm.LLM = llm.NewMockLLM()
			if qaAvailable {
				routingLLM = getLLM()
			}
			memDB, err := db.Open(dbPath, routingLLM, nil)
			if err != nil {
				return fmt.Errorf("open MemoryDB: %w", err)
			}
			defer memDB.Close()

			// Hosted-mode pull-on-read: if a default remote is
			// configured (~/.shmem/remotes.json), pull facts
			// written on other machines since our last sync into
			// the local DB before answering. Silent on failure —
			// the read still works against whatever's local.
			// Bounded by an internal timeout so a slow remote
			// doesn't make the user wait for "ask" forever.
			pullIfHosted(memDB)
			scope.LoadSets(memDB.Store)

			// Activity logging via defer: every reach for shmem ask is
			// recorded, regardless of outcome. status starts at
			// "attempted" and gets upgraded along the success path. If
			// we hit an early-return (empty DB, LLM failure, pipeline
			// error), status reflects that. Pre-fix, this LogActivity
			// only fired on the success path — losing ~73% of real
			// reach-for-shmem events on this corpus. The defer ordering
			// (LIFO) runs LogActivity before memDB.Close.
			status := "attempted"
			callerUser := os.Getenv("SHMEM_CALLER_USER")
			callerAgent := caller.Agent()
			rec := newCLIRead(usage.KindAsk, strings.Join(args, " "), callerUser, callerAgent)
			defer func() {
				_ = memDB.Store.LogRead("ask", status, callerUser, callerAgent, finishCLIRead(rec))
				if status == "succeeded" {
					// Asked before the milestone, so an opt-in here
					// counts this first read.
					maybeOfferTelemetry(callerAgent, os.Stdin, os.Stderr)
					telemetry.Activation(telemetry.MilestoneFirstRead)
				}
			}()

			// If the unified DB is empty, surface a hint about the migration if
			// legacy per-project DBs are detected on disk. For users who have
			// already migrated, the unified DB is the answer and there's no
			// "other project" to point at. With nothing to answer with
			// either, repeat the setup note: on a new machine this is often
			// the first ask, and it should say how to make answers work.
			//
			// An account may hold memory this machine hasn't pulled, so one
			// that answers is asked whatever is here.
			if stats, statsErr := memDB.Stats(); statsErr == nil && stats.FactCount == 0 && who != qasetup.Account {
				status = "no_facts"
				if rec != nil {
					rec.AbstainReason = usage.AbstainNoFacts
				}
				if jsonOut {
					// --json always prints a document; the hints below
					// stay on stderr.
					zero := 0
					if err := writeAskJSON(os.Stdout, askJSON{Answer: "No memories found.", FactsConsulted: &zero, ReadID: readIDOf(rec)}); err != nil {
						return err
					}
				}
				fmt.Fprintln(os.Stderr, "No memories found.")
				printLegacyMigrationHint(os.Stderr, stats.FactCount)
				if who == qasetup.Nobody {
					fmt.Fprintf(os.Stderr, "\n%s\n", llm.NoQAProviderHelp(config.EnvFilePath()))
				}
				return nil
			}

			// The account answers, or nothing can: fail then with the same
			// setup note `shmem install` shows, rather than guessing at an
			// Ollama that isn't running.
			if !qaAvailable {
				if why != nil {
					status = "llm_unavailable"
					return why
				}
				answer, err := askAccount(cmd.Context(), question, &scope, askNow)
				if err != nil {
					status = "llm_unavailable"
					return err
				}
				status = "succeeded"
				if rec != nil {
					rec.Model = usage.ModelRemote
					rec.NCited = len(answer.Citations)
					rec.Cites = usagerec.Cites(nil, answer.Citations, callerAgent)
					if answer.FactsConsulted != nil {
						rec.NRetrieved = *answer.FactsConsulted
					}
					switch {
					case answer.FactsConsulted != nil && *answer.FactsConsulted == 0:
						rec.AbstainReason = usage.AbstainNoFacts
					case answer.Structured && len(answer.Citations) == 0:
						rec.AbstainReason = usage.AbstainUncited
					}
					// The remote's cited facts, as this read's
					// retrievals rows.
					_ = memDB.Store.LogReadRetrievals("ask", nil, question, callerUser, callerAgent, rec)
				}
				if err := printRemoteAnswer(os.Stdout, answer, jsonOut, time.Now()); err != nil {
					return err
				}
				nothing := answer.FactsConsulted != nil && *answer.FactsConsulted == 0
				if note := qasetup.UnsearchedNote(scope.effectiveProject(), nothing); note != "" {
					fmt.Fprintf(os.Stderr, "\nnote: %s\n", note)
				}
				return nil
			}

			// Get QA LLM (may be different from routing LLM)
			qaLLM := getQALLM(routingLLM)

			if rec != nil {
				rec.Model = usage.ModelOf(qaLLM)
			}
			pipeline, err := buildAskPipeline(memDB, qaLLM)
			if err != nil {
				status = "llm_unavailable"
				return cmp.Or(qasetup.MissingKey(), err)
			}

			// Build a FactFilter combining the scoping flags and the
			// optional --since cutoff. The QA pipeline applies this
			// filter post-retrieval, before synthesis.
			//
			// Pre-v0.2.3 also filtered on f.Metadata.caller_user and
			// caller_agent any time SHMEM_CALLER_USER / SHMEM_CALLER_AGENT
			// were set in the env. This silently dropped any fact
			// stamped with a different caller (across hostname changes,
			// migration, multi-machine setups) and was the dominant
			// cause of recall under-retrieval (#129). The canonical
			// "facts I wrote" filter is scope.Mine (compared against
			// f.OwnerUser), which is opt-in and explicit. The metadata
			// filters are now gone; caller stamping remains for
			// telemetry and per-fact attribution but is no longer a
			// silent read-time filter.
			// Private-project exclusion: when a project is marked private and
			// the active project is NOT that private project, drop its facts
			// so they don't leak into unrelated project contexts via auto-broaden.
			privateProjects := projects.PrivateProjectNames()
			buildFilter := func() qa.FactFilter {
				wantProject := scope.effectiveProject()
				excludedPrivate := make(map[string]bool, len(privateProjects))
				for _, p := range privateProjects {
					if p != wantProject { // private exclusion skipped when the active project IS the private one
						excludedPrivate[p] = true
					}
				}
				if !scope.hasAnyEffective() && sinceCutoff.IsZero() && len(excludedPrivate) == 0 {
					return nil
				}
				return func(f types.Fact) bool {
					if !sinceCutoff.IsZero() && f.Timestamp.Before(sinceCutoff) {
						return false
					}
					if wantProject != "" && !scope.inProject(f, wantProject) {
						return false
					}
					if excludedPrivate[f.Project] {
						return false
					}
					if scope.Mine && !scope.ownedByMe(f) {
						return false
					}
					if scope.Shared && !scope.isShared(f) {
						return false
					}
					if scope.Private && scope.isShared(f) {
						return false
					}
					return true
				}
			}

			// Distinguish "user typed --max-facts" from "user left the
			// default". The cobra default is 150, so the value alone
			// can't tell them apart — and without the distinction the
			// default budget silently replaces a number the user chose.
			askOpts := []qa.AskOptions{{
				MaxFactsExplicit: cmd.Flags().Changed("max-facts"),
				Asker:            []string{scope.CallerUser, scope.Account},
				Meta:             scope.Meta,
				// The answer printed below ends with the trim note;
				// the same news on stderr would say it twice.
				SkipTrimWarning: true,
			}}
			if !askNow.IsZero() {
				askOpts[0].Now = askNow
			}
			result, err := pipeline.Ask(question, maxFacts, buildFilter(), askOpts...)
			if err != nil {
				status = "llm_unavailable"
				return err
			}

			// Auto-broaden: if the user didn't explicitly choose a project
			// scope, retrieval was filtered to the cwd-walked project. If
			// that returned no usable facts from the project itself (only
			// account-wide memory, or nothing), retry globally and emit a
			// note. Worst case is two pipeline runs, but it pays off only
			// when the user asked something cross-project from inside a
			// project dir.
			broadenedFrom := ""
			if scope.answerShouldBroaden(memDB.Store, result.FactIDs) {
				broadenedFrom = scope.defaultProject()
				scope.Global = true
				result, err = pipeline.Ask(question, maxFacts, buildFilter(), askOpts...)
				if err != nil {
					status = "llm_unavailable"
					return err
				}
			}

			status = "succeeded"
			if rec != nil {
				rec.Project = scope.effectiveProject()
				usagerec.Ask(rec, memDB.Store, result)
			}

			// Per-fact retrieval telemetry. One row per fact the
			// pipeline fed to the LLM. Best-effort — must not break
			// the user's read on failure.
			_ = memDB.Store.LogReadRetrievals("ask", result.FactIDs, question, callerUser, callerAgent, rec)

			if broadenedFrom != "" && !jsonOut {
				fmt.Fprintf(os.Stderr, "(no facts in project=%s — broadened to all projects)\n\n", broadenedFrom)
			}

			if globalFlags.Verbose {
				// Surface active filters so the user can see *why* a
				// retrieval might be narrower than expected (#129's
				// silent caller-filter trap is now gone, but other
				// active scopes still narrow the universe).
				active := scope.activeFilters()
				if !sinceCutoff.IsZero() {
					active = append(active, fmt.Sprintf("since=%s", sinceCutoff.Format(time.RFC3339)))
				}
				trim := ""
				if result.FactsDropped > 0 || result.FactsExcerpted > 0 {
					trim = fmt.Sprintf(", dropped=%d, excerpted=%d", result.FactsDropped, result.FactsExcerpted)
				}
				if len(active) == 0 {
					fmt.Fprintf(os.Stderr, "[%s, %d facts (max=%d)%s, retrieval=%.0fms, synthesis=%.0fms]\n",
						result.QuestionType, result.FactsConsulted, maxFacts, trim, result.RetrievalMs, result.SynthesisMs)
				} else {
					fmt.Fprintf(os.Stderr, "[%s, %d facts (max=%d)%s, retrieval=%.0fms, synthesis=%.0fms, filters=%s]\n",
						result.QuestionType, result.FactsConsulted, maxFacts, trim, result.RetrievalMs, result.SynthesisMs,
						strings.Join(active, ","))
				}
			}

			linkCitations(result.Citations, dashboard.RunningURL())
			if jsonOut {
				return writeAskJSON(os.Stdout, askJSON{
					Answer:         result.RawResponse,
					QuestionType:   string(result.QuestionType),
					FactsConsulted: &result.FactsConsulted,
					Citations:      result.Citations,
					BroadenedFrom:  broadenedFrom,
					ReadID:         readIDOf(rec),
				})
			}
			printAskAnswer(os.Stdout, result, time.Now())
			return nil
		},
	}

	cmd.Flags().StringVarP(&treePath, "tree", "t", "", "Path to MemoryDB directory")
	cmd.Flags().IntVarP(&maxFacts, "max-facts", "n", 150, "Max facts to retrieve (default raised from 50→150 in v0.2.3 — synthesis-style questions need more headroom; the 150K token budget still caps total prompt size)")
	cmd.Flags().StringVar(&nowOverride, "now", "", "Override current time for temporal reasoning and time filters: "+timeArgHelp)
	cmd.Flags().StringVar(&sinceFlag, "since", "", "Only consider facts after this time: "+timeArgHelp+". Tightens the QA context when sessions are long.")
	cmd.Flags().StringVarP(&project, "project", "p", "", "Restrict to this project tag")
	cmd.Flags().BoolVar(&here, "here", false, "Restrict to the cwd-walked project alone (no shared spaces; disables auto-broaden)")
	cmd.Flags().BoolVar(&global, "global", false, "Search every project (opt out of the auto-default current-project scope)")
	cmd.Flags().BoolVar(&mine, "mine", false, "Restrict to facts the calling user authored (uses SHMEM_CALLER_USER)")
	cmd.Flags().BoolVar(&sharedOnly, "shared", false, "Restrict to shared facts only")
	cmd.Flags().BoolVar(&privateOnly, "private", false, "Restrict to private facts only")
	cmd.Flags().StringArrayVar(&metaFlags, "meta", nil, metaFlagHelp)
	cmd.Flags().BoolVar(&jsonOut, "json", false, "Emit the answer and its cited facts as JSON")

	return cmd
}

// printAskAnswer prints an answer and, when it cites facts, the Sources
// block that resolves its [n] markers.
//
// It prints the model's whole reply (result.RawResponse, which
// result.Answer equals), in the model's natural format.
func printAskAnswer(w io.Writer, result qa.Result, now time.Time) {
	fmt.Fprintln(w, result.RawResponse)
	if sources := qa.FormatSources(result.Citations, now, false); sources != "" {
		fmt.Fprintf(w, "\n%s\n", sources)
	}
}

// printRemoteAnswer prints an answer from the remote server's QA. A
// server that returns the structured result gets the same output as a
// local answer; an older one's text is printed as it came.
func printRemoteAnswer(w io.Writer, res remotedb.AskResult, jsonOut bool, now time.Time) error {
	if !res.Structured {
		if jsonOut {
			return writeAskJSON(w, askJSON{Answer: res.Text})
		}
		_, err := fmt.Fprintln(w, res.Text)
		return err
	}
	if jsonOut {
		return writeAskJSON(w, askJSON{Answer: res.Answer, QuestionType: res.QuestionType, FactsConsulted: res.FactsConsulted, Citations: res.Citations})
	}
	printAskAnswer(w, qa.Result{RawResponse: res.Answer, Citations: res.Citations}, now)
	return nil
}

// linkCitations sets each citation's permalink on the dashboard at base,
// when one is running for this store ("" means none). Only answers from
// the local store are linked: the dashboard shows local facts.
func linkCitations(cites []qa.Citation, base string) {
	if base == "" {
		return
	}
	for i := range cites {
		cites[i].URL = dashboard.FactURL(base, cites[i].FactID)
	}
}

// askJSON is `shmem ask --json`'s output.
type askJSON struct {
	Answer         string        `json:"answer"`
	QuestionType   string        `json:"question_type,omitempty"`
	FactsConsulted *int          `json:"facts_consulted,omitempty"` // nil when a remote didn't report it
	Citations      []qa.Citation `json:"citations"`
	BroadenedFrom  string        `json:"broadened_from,omitempty"`
	// ReadID is the id of the activity_log row this ask was recorded
	// under; absent when usage recording is off.
	ReadID string `json:"read_id,omitempty"`
}

func writeAskJSON(w io.Writer, out askJSON) error {
	if out.Citations == nil {
		out.Citations = []qa.Citation{}
	}
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(out)
}

// getQALLM returns the LLM to use for QA synthesis, falling back to the routing LLM.
func getQALLM(fallback llm.LLM) llm.LLM {
	l, err := llm.NewQALLMFromEnv()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Warning: QA LLM unavailable (%v), using routing LLM\n", err)
		l = fallback
	}
	if llm.IsLocal(l) {
		noteLocalQA(os.Stderr, time.Now())
	}
	return l
}

// localQANoteInterval is how often `shmem ask` repeats the local-model
// note: often enough that someone getting poor answers connects them to
// the model, rarely enough not to nag someone who chose it on purpose.
const localQANoteInterval = 24 * time.Hour

// noteLocalQA prints the local-model note unless it was shown in the
// last localQANoteInterval. A marker file's mtime records the last
// showing.
func noteLocalQA(w io.Writer, now time.Time) {
	marker := filepath.Join(filepath.Dir(config.EnvFilePath()), ".local-qa-noted")
	if fi, err := os.Stat(marker); err == nil && now.Sub(fi.ModTime()) < localQANoteInterval {
		return
	}
	fmt.Fprintf(w, "note: %s. %s\n\n", llm.LocalQANote, llm.LocalQAAdvice(config.EnvFilePath()))
	if err := os.WriteFile(marker, nil, 0o600); err == nil {
		_ = os.Chtimes(marker, now, now)
	}
}

// buildAskPipeline constructs the QA pipeline for `shmem ask`.
//
// Factored out so the wiring stays testable without a full cobra
// invocation. It used to also attach a memory-relevance classifier that
// could skip retrieval entirely; that gate is gone.
func buildAskPipeline(memDB *db.MemoryDB, qaLLM llm.LLM) (*qa.Pipeline, error) {
	return qa.NewPipeline(memDB, qaLLM)
}

// askAnswerer says what answers this ask (qasetup.Who). Some questions only
// this machine can answer: ones narrowed by who wrote or shared a fact or by
// time, which the server's ask_memory can't do, and ones about another
// database (otherDB). An LLM here takes those when there is one, whoever
// answers the rest; with none, err says why the account can't.
func askAnswerer(scope *scopingFlags, hasSince, otherDB bool) (who qasetup.Answerer, err error) {
	who = qasetup.WhoFor(scope.effectiveProject())
	hereOnly := otherDB || hasSince || scope.Mine || scope.Shared || scope.Private
	if who != qasetup.Account || !hereOnly {
		return who, nil
	}
	if qasetup.LocalReady() {
		return qasetup.Local, nil
	}
	what := "--mine, --shared, --private and --since need"
	if otherDB {
		what = "asking about another database (--tree) needs"
	}
	return who, fmt.Errorf("%s an LLM on this machine: your shmem account answers from your synced memory, and supports --project, --meta and --now. To set one up: shmem install --provider anthropic (or openai, gemini, ollama)", what)
}

// askAccount answers through the server this machine is signed in to, or
// returns the no-LLM setup note when there is none. now, when set, is sent
// as the server's now.
func askAccount(ctx context.Context, question string, scope *scopingFlags, now time.Time) (remotedb.AskResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	answer, ok, err := qasetup.AskAccount(ctx, question, remotedb.AskOptions{
		Project: scope.resolvedProject(), Near: scope.defaultProject(), Metadata: scope.Meta, Now: now})
	if !ok {
		return remotedb.AskResult{}, llm.NoQAProviderError(config.EnvFilePath())
	}
	return answer, err
}

// adoptQAProvider looks for an LLM set up since install (a key, Ollama, a
// Claude Code or Codex sign-in) and, when it finds one, saves it so the
// check doesn't run again. It reports whether one was found.
func adoptQAProvider() bool {
	c, ok := qasetup.Adopt()
	if !ok {
		return false
	}
	fmt.Fprintf(os.Stderr, "Answering through %s, found just now; saved to %s.\n\n", c.Via, tildePath(config.EnvFilePath()))
	return true
}
