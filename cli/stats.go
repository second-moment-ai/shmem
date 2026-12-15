package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/usage"
)

// statsOpts are `shmem stats`'s flags.
type statsOpts struct {
	session       string
	project       string
	since         string
	json          bool
	effectiveness bool
}

func newStatsCmd() *cobra.Command {
	var o statsOpts
	cmd := &cobra.Command{
		Use:   "stats",
		Short: "Show what shmem captured and read: saves, skips, asks, recalls, latency",
		Long: `Summarizes this machine's usage log: capture hook runs (saved,
skipped by reason, failed) and reads (asks, recalls, abstentions, errors,
latency), with how many reads were attributed to an agent session.

The log is kept in the store's own database (activity_log, retrievals,
hook_runs and sessions) and never syncs. This summary shows counts and
timings only. Rows older than SHMEM_LOG_RETENTION (default 365d) are
pruned.

  shmem stats                       # everything recorded
  shmem stats --since 7d            # the last week (or an RFC 3339 time)
  shmem stats --session current     # this agent session
  shmem stats --project shmem       # reads tagged with one project
  shmem stats --effectiveness       # add use rate and read reach
  shmem stats --json                # the full summary, for scripts

--session current reads the session id from SHMEM_SESSION_ID,
CODEX_THREAD_ID or CLAUDE_CODE_SESSION_ID. --project narrows reads only:
hook runs carry no project.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runStats(cmd.OutOrStdout(), usageDBDir(), o, time.Now())
		},
	}
	cmd.Flags().StringVar(&o.session, "session", "", "Only this session id, or 'current'")
	cmd.Flags().StringVar(&o.project, "project", "", "Only reads tagged with this project")
	cmd.Flags().StringVar(&o.since, "since", "", "Only activity since a duration ago (7d, 48h, 90m) or an RFC 3339 time")
	cmd.Flags().BoolVar(&o.json, "json", false, "Emit the full summary as JSON")
	cmd.Flags().BoolVar(&o.effectiveness, "effectiveness", false, "Add use rate (asks that cited a fact) and read reach (sessions that read)")
	return cmd
}

// usageDBDir is the store directory whose usage log the CLI reads: the
// active DB path, as every writer resolves it.
func usageDBDir() string { return projects.GetActiveDBPath() }

// parseSince reads --since: a duration with a d (days), h, m or s suffix,
// or an RFC 3339 time. "" is no bound.
func parseSince(s string, now time.Time) (time.Time, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, nil
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, nil
	}
	if t, err := time.ParseInLocation("2006-01-02", s, time.Local); err == nil {
		return t, nil
	}
	if strings.HasSuffix(s, "d") {
		if n, err := strconv.Atoi(strings.TrimSuffix(s, "d")); err == nil && n >= 0 {
			return now.Add(-time.Duration(n) * 24 * time.Hour), nil
		}
	}
	if d, err := time.ParseDuration(s); err == nil && d >= 0 {
		return now.Add(-d), nil
	}
	return time.Time{}, fmt.Errorf("--since takes a duration (7d, 48h, 90m) or an RFC 3339 time, not %q", s)
}

// resolveStatsSession turns --session into an id. "current" reads the
// agent's environment; outside an agent (a plain terminal) it is the
// session the usage log saw most recently, named on stderr so it is never a
// silent guess.
func resolveStatsSession(s string, getenv func(string) string, dir string, errw io.Writer) (string, error) {
	if s != "current" {
		return s, nil
	}
	if id := usage.SessionFromEnv(getenv); id != "" {
		return id, nil
	}
	id, err := usage.LatestSession(dir)
	if err != nil {
		return "", fmt.Errorf("--session current: %w", err)
	}
	if id == "" {
		return "", fmt.Errorf("--session current: no session id in SHMEM_SESSION_ID, CODEX_THREAD_ID or CLAUDE_CODE_SESSION_ID, and the usage log has no sessions yet")
	}
	fmt.Fprintf(errw, "--session current: not run from an agent; using the latest session, %s\n", id)
	return id, nil
}

// statsJSON is `shmem stats --json`: the full usage.Summary, plus the
// skip split and the effectiveness figures. Times are omitted when zero.
type statsJSON struct {
	Filter struct {
		SessionID string     `json:"session_id,omitempty"`
		Project   string     `json:"project,omitempty"`
		Since     *time.Time `json:"since,omitempty"`
	} `json:"filter"`

	Saved               int            `json:"saved"`
	Skipped             int            `json:"skipped"`        // user-visible skips only
	SkipReasons         map[string]int `json:"skip_reasons"`   // user-visible
	InternalSkips       int            `json:"internal_skips"` // dedup / deferred
	InternalSkipReasons map[string]int `json:"internal_skip_reasons"`
	Failed              int            `json:"failed"`
	LastFailure         *time.Time     `json:"last_failure,omitempty"`

	Asks            int            `json:"asks"`
	AsksUsed        int            `json:"asks_used"`
	AskErrors       int            `json:"ask_errors"`
	Recalls         int            `json:"recalls"`
	AbstainNoFacts  int            `json:"abstain_no_facts"`
	AbstainUncited  int            `json:"abstain_uncited"`
	Errors          int            `json:"errors"`
	P50TotalMs      int64          `json:"p50_total_ms"`
	P95TotalMs      int64          `json:"p95_total_ms"`
	SessionCoverage float64        `json:"session_coverage"`
	BySessionSource map[string]int `json:"by_session_source"`
	LastRead        *time.Time     `json:"last_read,omitempty"`

	Effectiveness *statsEffectiveness `json:"effectiveness,omitempty"`
}

type statsEffectiveness struct {
	UseRate          *float64 `json:"use_rate"` // null: no completed asks
	CompletedAsks    int      `json:"completed_asks"`
	Sessions         int      `json:"sessions"`
	SessionsWithRead int      `json:"sessions_with_read"`
	ReadReach        *float64 `json:"read_reach"` // null: no sessions
}

func timePtr(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

func runStats(w io.Writer, dir string, o statsOpts, now time.Time) error {
	since, err := parseSince(o.since, now)
	if err != nil {
		return err
	}
	session, err := resolveStatsSession(o.session, os.Getenv, dir, os.Stderr)
	if err != nil {
		return err
	}
	f := usage.Filter{SessionID: session, Project: o.project, Since: since}
	s, err := usage.LoadSummary(dir, f)
	if err != nil {
		return fmt.Errorf("read usage log: %w", err)
	}
	var eff *statsEffectiveness
	if o.effectiveness {
		eff = &statsEffectiveness{CompletedAsks: s.Asks - s.AskErrors}
		if r, ok := s.UseRate(); ok {
			eff.UseRate = &r
		}
		eff.Sessions, eff.SessionsWithRead, err = usage.LoadReach(dir, f)
		if err != nil {
			return fmt.Errorf("read usage log: %w", err)
		}
		if eff.Sessions > 0 {
			r := float64(eff.SessionsWithRead) / float64(eff.Sessions)
			eff.ReadReach = &r
		}
	}

	userSkips, userReasons, internal := s.UserSkips()
	if o.json {
		var j statsJSON
		j.Filter.SessionID, j.Filter.Project, j.Filter.Since = session, o.project, timePtr(since)
		j.Saved, j.Skipped, j.SkipReasons, j.Failed = s.Saved, userSkips, userReasons, s.Failed
		j.InternalSkips = s.Skipped - userSkips
		j.InternalSkipReasons = internal
		j.LastFailure = timePtr(s.LastFailureTs)
		j.Asks, j.AsksUsed, j.AskErrors, j.Recalls = s.Asks, s.AsksUsed, s.AskErrors, s.Recalls
		j.AbstainNoFacts, j.AbstainUncited, j.Errors = s.AbstainNoFacts, s.AbstainUncited, s.Errors
		j.P50TotalMs, j.P95TotalMs = s.P50TotalMs, s.P95TotalMs
		j.SessionCoverage, j.BySessionSource = s.SessionCoverage, s.BySessionSource
		j.LastRead = timePtr(s.LastReadTs)
		j.Effectiveness = eff
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(j)
	}

	var scope []string
	if session != "" {
		scope = append(scope, "session "+session)
	}
	if o.project != "" {
		scope = append(scope, "project "+o.project)
	}
	if !since.IsZero() {
		scope = append(scope, "since "+since.Local().Format("2006-01-02 15:04"))
	}
	if len(scope) > 0 {
		fmt.Fprintf(w, "Scope:    %s\n", strings.Join(scope, ", "))
	}

	capture := fmt.Sprintf("%d saved, %d skipped, %d failed", s.Saved, userSkips, s.Failed)
	fmt.Fprintf(w, "Capture:  %s\n", capture)
	if userSkips > 0 {
		fmt.Fprintf(w, "          skipped: %s\n", countList(userReasons))
	}
	if !s.LastFailureTs.IsZero() {
		fmt.Fprintf(w, "          last failure %s\n", agoLine(s.LastFailureTs, now))
	}

	if s.Reads() == 0 {
		fmt.Fprintln(w, "Reads:    none")
	} else {
		fmt.Fprintf(w, "Reads:    %d asks (%d used), %d recalls\n", s.Asks, s.AsksUsed, s.Recalls)
		fmt.Fprintf(w, "          abstained: %d no facts, %d uncited; %d errors\n", s.AbstainNoFacts, s.AbstainUncited, s.Errors)
		fmt.Fprintf(w, "Latency:  p50 %s, p95 %s\n", msLabel(s.P50TotalMs), msLabel(s.P95TotalMs))
		fmt.Fprintf(w, "Sessions: %.0f%% of reads attributed (%s)\n", s.SessionCoverage*100, countList(s.BySessionSource))
		fmt.Fprintf(w, "          last read %s\n", agoLine(s.LastReadTs, now))
	}

	if eff != nil {
		use := "n/a (no completed asks)"
		if eff.UseRate != nil {
			use = fmt.Sprintf("%.0f%% (%d of %d completed asks cited a fact)", *eff.UseRate*100, s.AsksUsed, eff.CompletedAsks)
		}
		fmt.Fprintf(w, "Use rate: %s\n", use)
		reach := "n/a (no captured sessions)"
		if eff.ReadReach != nil {
			reach = fmt.Sprintf("%.0f%% (%d of %d captured sessions read memory)", *eff.ReadReach*100, eff.SessionsWithRead, eff.Sessions)
		}
		fmt.Fprintf(w, "Reach:    %s\n", reach)
	}
	return nil
}

// countList renders a reason→count map as "a 3, b 1", largest first.
func countList(m map[string]int) string {
	type kv struct {
		k string
		v int
	}
	var kvs []kv
	for k, v := range m {
		if v == 0 {
			continue
		}
		if k == "" {
			k = "unspecified"
		}
		kvs = append(kvs, kv{k, v})
	}
	sort.Slice(kvs, func(i, j int) bool {
		if kvs[i].v != kvs[j].v {
			return kvs[i].v > kvs[j].v
		}
		return kvs[i].k < kvs[j].k
	})
	parts := make([]string, len(kvs))
	for i, e := range kvs {
		parts[i] = fmt.Sprintf("%s %d", e.k, e.v)
	}
	return strings.Join(parts, ", ")
}

func msLabel(ms int64) string {
	if ms >= 1000 {
		return fmt.Sprintf("%.1fs", float64(ms)/1000)
	}
	return fmt.Sprintf("%dms", ms)
}

func agoLine(t, now time.Time) string {
	return fmt.Sprintf("%s (%s ago)", t.Local().Format("2006-01-02 15:04"), formatDuration(now.Sub(t)))
}
