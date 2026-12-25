package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/view"
)

func newViewCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "view",
		Short: "The view index: keyed summaries and verbatim rules over your facts (experimental, opt-in)",
		Long: `The view index is an incrementally maintained view over your facts:
keyed rows (a project, a person, a task family, the scope a rule applies
to), each with a merged summary and an append-only list of rules,
preferences and decisions kept verbatim.

It is off by default. Set SHMEM_VIEW=1 to turn it on; the capture hooks
then keep it up to date in the background, and the MCP server offers
read_view. SHMEM_VIEW_PROVIDER / SHMEM_VIEW_MODEL pick the model that
maintains it (default: the scan model).`,
	}
	cmd.AddCommand(newViewUpdateCmd(), newViewReadCmd(), newViewListCmd(), newViewCompactCmd(), newViewStatusCmd(), newViewResetCmd())
	return cmd
}

func errViewDisabled() error {
	return fmt.Errorf("the view index is off; set %s=1 to turn it on", view.EnvEnable)
}

func openViewDB() (*db.MemoryDB, string, error) {
	path := projects.GetActiveDBPath()
	memDB, err := db.Open(path, llm.NewMockLLM(), nil)
	if err != nil {
		return nil, "", fmt.Errorf("open memory store at %s: %w", path, err)
	}
	return memDB, path, nil
}

func newViewUpdateCmd() *cobra.Command {
	var (
		background  bool
		noFlush     bool
		settle      time.Duration
		maxFacts    int
		concurrency int
		batchChars  int
		window      int
		v2          bool
		v2opt       view.Options
		redream     int
		redreamKeys string
		diagnose    bool
	)
	cmd := &cobra.Command{
		Use:   "update",
		Short: "Fold facts that arrived since the last update into the view",
		RunE: func(cmd *cobra.Command, args []string) error {
			if !view.Enabled() {
				if background {
					return nil
				}
				return errViewDisabled()
			}
			memDB, path, err := openViewDB()
			if err != nil {
				if background {
					return nil
				}
				return err
			}
			defer memDB.Close()
			release := view.TryLock(path)
			if release == nil {
				if background {
					return nil
				}
				return errors.New("another view update is running")
			}
			defer release()

			l, err := view.LLMFromEnv()
			if err != nil {
				if background {
					return nil
				}
				return err
			}
			opt := view.Options{
				Settle:      settle,
				MaxFacts:    maxFacts,
				Concurrency: concurrency,
				BatchChars:  batchChars,
				WindowFacts: window,
				Flush:       !background && !noFlush,
				Embedder:    llm.EmbedderFromEnv(),
			}
			if redream > 0 || diagnose {
				v2 = true
			}
			if v2 {
				opt.EpisodeChars, opt.DreamChars, opt.DreamGrowth = v2opt.EpisodeChars, v2opt.DreamChars, v2opt.DreamGrowth
				opt.RowWords, opt.LessonWords = v2opt.RowWords, v2opt.LessonWords
				opt.DrillChars, opt.Families, opt.ReclusterGrowth = v2opt.DrillChars, v2opt.Families, v2opt.ReclusterGrowth
				if redreamKeys != "" {
					b, err := os.ReadFile(redreamKeys)
					if err != nil {
						return err
					}
					opt.OnlyKeys = map[string]bool{}
					for _, k := range strings.Fields(string(b)) {
						opt.OnlyKeys[k] = true
					}
				}
				if opt.DreamLLM, err = view.DreamLLMFromEnv(); err != nil {
					return err
				}
			}
			if !background {
				opt.Log = func(format string, a ...any) { fmt.Fprintf(os.Stderr, format+"\n", a...) }
			}
			m, err := view.NewMaintainer(memDB.Store, l, opt)
			if err != nil {
				return err
			}
			ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
			defer stop()
			start := time.Now()
			update := m.Update
			if v2 {
				update = m.UpdateV2
			}
			if redream > 0 {
				update = func(ctx context.Context) (view.Stats, error) {
					n, err := m.Redream(ctx, redream)
					return view.Stats{Merges: n}, err
				}
			}
			if diagnose {
				update = func(ctx context.Context) (view.Stats, error) {
					n, err := m.Diagnose(ctx)
					return view.Stats{Merges: n}, err
				}
			}
			stats, err := update(ctx)
			if background {
				return nil
			}
			fmt.Printf("Read %d facts in %d batches (%d failed); %d rows touched, %d exceptions, %d notes, %d merges; cursor %d (%s).\n",
				stats.Facts, stats.Batches, stats.Failed, stats.Rows, stats.Exceptions, stats.Notes, stats.Merges, stats.Cursor,
				time.Since(start).Round(time.Second))
			if stats.Held {
				fmt.Println("Held back facts younger than the settle time; the next update reads them.")
			}
			printUsage()
			return err
		},
	}
	cmd.Flags().BoolVar(&background, "background", false, "Run quietly, skip if another update is running, and leave small merges for later")
	cmd.Flags().BoolVar(&noFlush, "no-flush", false, "Leave pending notes unmerged unless they pass the merge threshold")
	cmd.Flags().DurationVar(&settle, "settle", 0, "Hold back facts younger than this (default 2m; negative: none)")
	cmd.Flags().IntVar(&maxFacts, "max-facts", 0, "Stop after about this many facts (0: no limit)")
	cmd.Flags().IntVar(&concurrency, "concurrency", 0, "Model calls to run at once (default 4)")
	cmd.Flags().IntVar(&batchChars, "batch-chars", 0, "Characters of records per routing call (default 16000)")
	cmd.Flags().IntVar(&window, "window", 0, "Facts read per window; the cursor moves once per window (default 1000)")
	cmd.Flags().BoolVar(&v2, "v2", false, "History-aware view (experimental): digest sessions into episodes, rewrite rows from their history, and write a lesson layer")
	cmd.Flags().IntVar(&v2opt.EpisodeChars, "episode-chars", 0, "v2: characters of records per episode call (default 60000)")
	cmd.Flags().IntVar(&v2opt.DreamChars, "dream-chars", 0, "v2: history characters one rewrite sees; longer histories are folded (default 400000)")
	cmd.Flags().Float64Var(&v2opt.DreamGrowth, "dream-growth", 0, "v2: rewrite a row when its history grows by this fraction (default 0.5)")
	cmd.Flags().IntVar(&v2opt.RowWords, "row-words", 0, "v2: words per row (default 350)")
	cmd.Flags().IntVar(&redream, "redream", 0, "v2: read no facts; rebuild rows and lessons from the existing episodes, replaying this many episodes per step")
	cmd.Flags().IntVar(&v2opt.LessonWords, "lesson-words", 0, "v2: words in the lesson layer (default 700)")
	cmd.Flags().IntVar(&v2opt.DrillChars, "drill-chars", 0, "v2: raw-record characters the rewrite of a task row (or a project or org row of up to 80 sessions) sees when its history has failures (default 80000; negative: off)")
	cmd.Flags().BoolVar(&diagnose, "diagnose", false, "v2: read no facts; rewrite each task row with judged failures with a diagnosis of what decided pass or fail, then the lesson layer")
	cmd.Flags().StringVar(&redreamKeys, "redream-keys", "", "v2: with --redream or --diagnose, touch only the rows whose keys this file lists (one per line); the others keep their text")
	cmd.Flags().BoolVar(&v2opt.Families, "families", true, "v2: assign task families against a persistent registry")
	cmd.Flags().Float64Var(&v2opt.ReclusterGrowth, "recluster-growth", 0, "v2: rebuild the task families from all sessions at once when sessions grow by this fraction, and at the end of a run that added a tenth more (default 1; negative: off)")
	return cmd
}

func printUsage() {
	u := llm.UsageSnapshot()
	if len(u) == 0 {
		return
	}
	models := make([]string, 0, len(u))
	for m := range u {
		models = append(models, m)
	}
	sort.Strings(models)
	for _, m := range models {
		fmt.Printf("Tokens (%s): %d calls, %d in, %d out.\n", m, u[m].Calls, u[m].InputTokens, u[m].OutputTokens)
	}
}

func newViewReadCmd() *cobra.Command {
	var (
		project string
		limit   int
		maxEx   int
		asJSON  bool
		fopt    view.FormatOptions
	)
	cmd := &cobra.Command{
		Use:   "read [task or question...]",
		Short: "Show the view rows relevant to a task",
		Example: `  shmem view read "write the release notes"
  shmem view read --project api "add a database migration"`,
		RunE: func(cmd *cobra.Command, args []string) error {
			memDB, _, err := openViewDB()
			if err != nil {
				return err
			}
			defer memDB.Close()
			res, err := view.Read(memDB.Store, strings.Join(args, " "), view.ReadOptions{Project: project, Limit: limit, MaxExceptions: maxEx})
			if err != nil {
				return err
			}
			if asJSON {
				enc := json.NewEncoder(os.Stdout)
				enc.SetIndent("", "  ")
				return enc.Encode(res)
			}
			fmt.Print(view.Format(res, fopt))
			return nil
		},
	}
	cmd.Flags().StringVarP(&project, "project", "p", "", "Only this project's rows (default: all)")
	cmd.Flags().IntVarP(&limit, "limit", "n", 5, "Rows to show")
	cmd.Flags().IntVar(&maxEx, "max-exceptions", 25, "Exceptions to show per group (the requester's, general; others' get a third)")
	cmd.Flags().IntVar(&fopt.MaxLines, "max-lines", 0, "Cut the output to this many lines, least decisive content first (0: no bound)")
	cmd.Flags().IntVar(&fopt.MaxBytes, "max-bytes", 0, "Cut the output to this many bytes, least decisive content first (0: no bound)")
	cmd.Flags().IntVar(&fopt.MaxSummary, "max-summary", 1500, "Clip each row's summary to this many bytes (negative: no clip)")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Print JSON")
	return cmd
}

func newViewListCmd() *cobra.Command {
	var (
		project string
		asJSON  bool
	)
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List the view's rows",
		RunE: func(cmd *cobra.Command, args []string) error {
			memDB, _, err := openViewDB()
			if err != nil {
				return err
			}
			defer memDB.Close()
			if ok, err := memDB.Store.HasView(); err != nil || !ok {
				fmt.Println("The view is empty.")
				return err
			}
			rows, err := memDB.Store.ViewRows(project)
			if err != nil {
				return err
			}
			if asJSON {
				enc := json.NewEncoder(os.Stdout)
				enc.SetIndent("", "  ")
				return enc.Encode(rows)
			}
			for _, r := range rows {
				flag := ""
				if r.Stale {
					flag = " stale"
				}
				fmt.Printf("%-12s %-40s %5d facts %4d exceptions %3d pending %5d chars%s\n",
					orDefault(r.Project), r.Key, r.Sources, len(r.Exceptions), len(r.Pending), len(r.Summary), flag)
			}
			return nil
		},
	}
	cmd.Flags().StringVarP(&project, "project", "p", "", "Only this project's rows (default: all)")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Print every row, with its text and exceptions, as JSON")
	return cmd
}

func orDefault(p string) string {
	if p == "" {
		return "(default)"
	}
	return p
}

func newViewCompactCmd() *cobra.Command {
	var (
		project   string
		staleOnly bool
	)
	cmd := &cobra.Command{
		Use:   "compact [key]",
		Short: "Rebuild row summaries from all their notes at once",
		Long: `Incremental merges depend on the order notes arrive in and drift over
time. compact rebuilds each selected row's summary from all of its notes
in one pass, oldest first. Exceptions are not touched.

With no key, every row is rebuilt; --stale rebuilds only rows a deleted
fact fed.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !view.Enabled() {
				return errViewDisabled()
			}
			memDB, path, err := openViewDB()
			if err != nil {
				return err
			}
			defer memDB.Close()
			release := view.TryLock(path)
			if release == nil {
				return errors.New("a view update is running")
			}
			defer release()
			l, err := view.LLMFromEnv()
			if err != nil {
				return err
			}
			m, err := view.NewMaintainer(memDB.Store, l, view.Options{
				Log: func(format string, a ...any) { fmt.Fprintf(os.Stderr, format+"\n", a...) },
			})
			if err != nil {
				return err
			}
			key := ""
			if len(args) == 1 {
				key = args[0]
			}
			n, err := m.Compact(cmd.Context(), project, key, staleOnly)
			fmt.Printf("Compacted %d rows.\n", n)
			printUsage()
			return err
		},
	}
	cmd.Flags().StringVarP(&project, "project", "p", "", "Only this project's rows (default: all)")
	cmd.Flags().BoolVar(&staleOnly, "stale", false, "Only rows a deleted fact fed")
	return cmd
}

func newViewStatusCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "Show how far the view has read and how big it is",
		RunE: func(cmd *cobra.Command, args []string) error {
			memDB, _, err := openViewDB()
			if err != nil {
				return err
			}
			defer memDB.Close()
			fmt.Printf("Enabled: %v (%s)\n", view.Enabled(), view.EnvEnable)
			ok, err := memDB.Store.HasView()
			if err != nil {
				return err
			}
			if !ok {
				fmt.Println("The view has not been built.")
				return nil
			}
			cur, _ := memDB.Store.ViewState("cursor")
			last, _ := memDB.Store.LastReceived()
			rows, err := memDB.Store.ViewRows("")
			if err != nil {
				return err
			}
			var ex, pending, stale, chars int
			for _, r := range rows {
				ex += len(r.Exceptions)
				pending += len(r.Pending)
				chars += len(r.Summary)
				for _, e := range r.Exceptions {
					chars += len(e.Text)
				}
				if r.Stale {
					stale++
				}
			}
			if cur == "" {
				cur = "0"
			}
			fmt.Printf("Cursor: %s of %d\nRows: %d (%d stale)\nExceptions: %d\nPending notes: %d\nSize: %d characters of summaries and exceptions\n",
				cur, last, len(rows), stale, ex, pending, chars)
			return nil
		},
	}
}

func newViewResetCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "reset",
		Short: "Empty the view so the next update rebuilds it from the first fact",
		RunE: func(cmd *cobra.Command, args []string) error {
			memDB, path, err := openViewDB()
			if err != nil {
				return err
			}
			defer memDB.Close()
			release := view.TryLock(path)
			if release == nil {
				return errors.New("a view update is running")
			}
			defer release()
			if err := memDB.Store.ResetView(); err != nil {
				return err
			}
			fmt.Println("The view is empty; `shmem view update` rebuilds it.")
			return nil
		},
	}
}

// viewSpawnInterval spaces background view updates spawned by hooks.
const viewSpawnInterval = 5 * time.Minute

// maybeSpawnViewUpdate starts a detached `shmem view update
// --background` after a capture when the view is on, at most once per
// viewSpawnInterval, so the capture itself never waits on the view.
func maybeSpawnViewUpdate(dbPath string) {
	if !view.Enabled() || os.Getenv("SHMEM_INCOGNITO") != "" {
		return
	}
	marker := filepath.Join(dbPath, "view-spawned")
	if fi, err := os.Stat(marker); err == nil && time.Since(fi.ModTime()) < viewSpawnInterval {
		return
	}
	if err := os.WriteFile(marker, nil, 0o600); err != nil {
		return
	}
	now := time.Now()
	_ = os.Chtimes(marker, now, now)
	_ = spawnViewUpdate()
}

// spawnViewUpdate starts the detached update. A variable so tests can
// observe spawns without starting processes.
var spawnViewUpdate = func() error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	c := exec.Command(exe, "view", "update", "--background")
	c.Stdout, c.Stderr, c.Stdin = nil, nil, nil
	if err := c.Start(); err != nil {
		return err
	}
	return c.Process.Release()
}
