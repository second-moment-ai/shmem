package mcpserver

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/second-moment-ai/shmem/internal/distill"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/ops"
	"github.com/second-moment-ai/shmem/internal/permissions"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/remotedb"
	"github.com/second-moment-ai/shmem/internal/shares"
	"github.com/second-moment-ai/shmem/internal/sharestatus"
	"github.com/second-moment-ai/shmem/internal/sharing"
	"github.com/second-moment-ai/shmem/internal/staging"
	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/types"
)

// The sharing operations: the account's sharing setting and rules,
// scans, distillation, shares and unshares, nominations, project grants,
// and the projects shared with the account. The MCP sharing tools run
// them (sharing_tools.go, share_rules_tools.go, share_updates.go,
// tools_groups.go), and the HTTP API serves them.

func init() {
	for _, op := range []ops.Handler{
		opSharingGet, opSharingSet, opShareRulesGet, opShareRulesSet,
		opScansCreate, opScansGet, opDistillationsCreate,
		opSharesCreate, opSharesDelete, opShareUpdatesTake,
		opNominationsForget, opNominationsRetarget, opShareHistoryImport,
		opProjectGrantsCreate, opProjectGrantsDelete, opSharedProjectsList,
	} {
		operations.Add(op)
	}
	for tool, names := range map[string][]string{
		"set_sharing":          {"sharing.set"},
		"share_status":         {"sharing.get"},
		"get_share_rules":      {"share_rules.get"},
		"set_share_rules":      {"share_rules.set"},
		"scan_shares":          {"scans.create", "scans.get"},
		"distill_facts":        {"distillations.create"},
		"share_facts":          {"shares.create"},
		"unshare_facts":        {"shares.delete"},
		"share_updates":        {"share_updates.take"},
		"forget_nomination":    {"nominations.forget"},
		"retarget_nomination":  {"nominations.retarget"},
		"import_share_history": {"share_history.import"},
		"share_project":        {"project_grants.create"},
		"unshare_project":      {"project_grants.delete"},
		"list_shared_projects": {"shared_projects.list"},
	} {
		toolOperations[tool] = names
	}
}

// classifySharing is classify, knowing the sharing packages' sentinels
// too.
func classifySharing(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, staging.ErrInvalidRequest), errors.Is(err, staging.ErrReplayFuture):
		return ops.Wrap(ops.Invalid, err)
	case errors.Is(err, staging.ErrAlreadyNominated), errors.Is(err, staging.ErrRulesConflict):
		return ops.Wrap(ops.Conflict, err)
	case errors.Is(err, permissions.ErrPermissionDenied):
		return ops.Wrap(ops.Forbidden, err)
	case errors.Is(err, permissions.ErrGroupNotFound), errors.Is(err, permissions.ErrNoGrant):
		return ops.Wrap(ops.NotFound, err)
	case errors.Is(err, permissions.ErrInvalidPermission), errors.Is(err, sharing.ErrReadNotShareable):
		return ops.Wrap(ops.Invalid, err)
	}
	return classify(err)
}

// sharingWorkspaceOf is the caller's sharing workspace, refusing when
// sharing is off for them (the tools that share or scan).
func sharingWorkspaceOf(c ops.Caller) (sharingWorkspace, error) {
	ws, err := workspaceForScope(scopeOf(c), c.Agent)
	return ws, classifySharing(err)
}

// scanLLM is the model scans and distillation run on: the configured
// scan model, else the server's routing model.
func scanLLM() llm.LLM {
	if q, err := llm.NewScanLLMFromEnv(); err == nil {
		return q
	}
	return viewLLM()
}

// --- sharing.get / sharing.set ---

// SharingStatus is the account's sharing setup: its spaces, nominations
// awaiting review, recent auto-shares, and its share-rules
// configuration. Fields are in name order, as share_status has always
// printed them.
type SharingStatus struct {
	AutoProjects   map[string]string     `json:"auto_projects"`
	AutoShared     []staging.Item        `json:"auto_shared,omitempty"`
	DefaultTarget  string                `json:"default_target"`
	LastScan       time.Time             `json:"last_scan,omitzero"`
	Never          []staging.Rule        `json:"never"`
	Nominations    []staging.Item        `json:"nominations"`
	Projects       []staging.ProjectRule `json:"projects"`
	Replay         *staging.ReplayState  `json:"replay,omitempty"`
	Rules          []staging.Rule        `json:"rules"`
	ScansStopped   bool                  `json:"scans_stopped,omitempty"`
	SharingOff     bool                  `json:"sharing_off,omitempty"`
	Spaces         []sharestatus.Space   `json:"spaces"`
	TargetWarnings []string              `json:"target_warnings,omitempty"`
	Unreadable     int                   `json:"unreadable,omitempty"`
	UnreadableAt   *time.Time            `json:"unreadable_at,omitempty"`
	Window         string                `json:"window"`
}

var opSharingGet = &ops.Op[struct{}, SharingStatus]{
	Info: ops.Info{Name: "sharing.get", Summary: "The account's sharing setup: spaces, nominations awaiting review, recent auto-shares, and share rules.",
		Kind: ops.Read, HTTP: ops.Route{Method: "GET", Path: "/v1/sharing"}},
	Run: func(_ context.Context, c ops.Caller, _ struct{}) (SharingStatus, error) {
		ws, err := workspaceOf(c)
		if err != nil {
			return SharingStatus{}, err
		}
		sum, err := shareStatusFor(ws)
		if err != nil {
			return SharingStatus{}, classifySharing(err)
		}
		cfg, _ := staging.LoadRulesConfigFor(ws.Pub)
		st := SharingStatus{
			Spaces: sum.Spaces, Nominations: sum.Nominations, Window: sum.Window,
			Rules: cfg.Rules, Never: cfg.Never, Projects: cfg.Projects,
			DefaultTarget: cfg.DefaultTarget(), AutoProjects: sum.AutoProjects,
			LastScan: sum.LastScan, Replay: sum.Replay, ScansStopped: sum.ScansStopped,
		}
		if len(sum.AutoShared) > 0 {
			st.AutoShared = sum.AutoShared
		}
		if sum.Unreadable > 0 {
			at := sum.UnreadableAt
			st.Unreadable, st.UnreadableAt = sum.Unreadable, &at
		}
		st.TargetWarnings = targetWarnings(ws.Pub, sum.Nominations, cfg)
		st.SharingOff = !staging.AccountSharingEnabled(ws.Root())
		return st, nil
	},
}

type sharingSetIn struct {
	Enabled bool `json:"enabled"`
	// IfUnset sets it only if the account has never set it.
	IfUnset bool `json:"if_unset,omitempty"`
}

var opSharingSet = &ops.Op[sharingSetIn, SetSharingResult]{
	Info: ops.Info{Name: "sharing.set", Summary: "Turn sharing on or off for the account.",
		Kind: ops.Write, HTTP: ops.Route{Method: "PUT", Path: "/v1/sharing"}},
	Run: func(_ context.Context, c ops.Caller, in sharingSetIn) (SetSharingResult, error) {
		if c.User == "" {
			return SetSharingResult{}, ops.Wrap(ops.Unauthenticated, staging.ErrNoServer)
		}
		res, err := setSharing(scopeOf(c), c.Agent, in.Enabled, in.IfUnset)
		return res, classifySharing(err)
	},
}

// --- share_rules.get / share_rules.set ---

var opShareRulesGet = &ops.Op[struct{}, staging.RulesDoc]{
	Info: ops.Info{Name: "share_rules.get", Summary: "The account's share rules (share-rules.yml) as text, with its version.",
		Kind: ops.Read, HTTP: ops.Route{Method: "GET", Path: "/v1/share-rules"}},
	Run: func(_ context.Context, c ops.Caller, _ struct{}) (staging.RulesDoc, error) {
		ws, err := workspaceOf(c)
		if err != nil {
			return staging.RulesDoc{}, err
		}
		doc, err := staging.ReadRules(ws.Root())
		return doc, classifySharing(err)
	},
}

type shareRulesSetIn struct {
	Content string `json:"content"`
	// Version is the version the edit was based on; a stale one is a
	// conflict and writes nothing.
	Version string `json:"version,omitempty"`
	// IfDefault writes only while the rules are still the starter rules.
	IfDefault bool `json:"if_default,omitempty"`
}

// ShareRulesWrite is what writing the share rules did.
type ShareRulesWrite struct {
	Applied  bool     `json:"applied"`
	Version  string   `json:"version"`
	Warnings []string `json:"warnings,omitempty"`
}

var opShareRulesSet = &ops.Op[shareRulesSetIn, ShareRulesWrite]{
	Info: ops.Info{Name: "share_rules.set", Summary: "Replace the account's share rules, based on the version read.",
		Kind: ops.Write, HTTP: ops.Route{Method: "PUT", Path: "/v1/share-rules"}},
	Run: func(_ context.Context, c ops.Caller, in shareRulesSetIn) (ShareRulesWrite, error) {
		ws, err := workspaceOf(c)
		if err != nil {
			return ShareRulesWrite{}, err
		}
		version := in.Version
		if in.IfDefault {
			cur, err := staging.ReadRules(ws.Root())
			if err != nil {
				return ShareRulesWrite{}, classifySharing(err)
			}
			if cur.Customized {
				return ShareRulesWrite{Applied: false, Version: cur.Version}, nil
			}
			version = cur.Version
		}
		newVersion, err := staging.WriteRules(ws.Root(), in.Content, version)
		if err != nil {
			return ShareRulesWrite{}, classifySharing(err)
		}
		out := ShareRulesWrite{Applied: true, Version: newVersion}
		if cfg, err := staging.ParseRules([]byte(in.Content)); err == nil {
			out.Warnings = targetWarnings(ws.Pub, nil, cfg)
		}
		return out, nil
	},
}

// --- scans.create / scans.get ---

// ScanJob is a share scan: of the facts written since the last one
// (recent), or a replay of older memory under the current rules
// (replay). A recent scan's job is kept in this process's memory for
// scanJobTTL and is lost on a restart; the nominations it made are not.
// A replay's progress is recorded with the account and outlives the
// process.
type ScanJob struct {
	ID    string `json:"id"`
	Kind  string `json:"kind"`  // recent or replay
	State string `json:"state"` // running, done, failed, or superseded (a replay another replaced)
	// Message is the scan's outcome in words, when it has one.
	Message  string               `json:"message,omitempty"`
	Result   *staging.ScanResult  `json:"result,omitempty"`
	Replay   *staging.ReplayState `json:"replay,omitempty"`
	Progress *ScanProgress        `json:"progress,omitempty"`
	Error    string               `json:"error,omitempty"`
	Started  time.Time            `json:"started"`
	Finished time.Time            `json:"finished,omitzero"`
}

// ScanProgress is how far a replay has got.
type ScanProgress struct {
	Facts        int `json:"facts"`
	Total        int `json:"total"`
	Segments     int `json:"segments"`
	SegmentsDone int `json:"segments_done"`
}

type scansCreateIn struct {
	// Since replays memory from this time ("all" for all of it) instead
	// of scanning what's new.
	Since string `json:"since,omitempty"`
	// AutoShare lets a replay's share-mode rules share without review.
	AutoShare bool `json:"auto_share,omitempty"`
	// Replace starts a replay even while another is under way, replacing
	// it; without it, a second replay is a conflict.
	Replace bool `json:"replace,omitempty"`
}

// scanJobTTL is how long a finished recent scan's job is kept;
// maxScanJobs how many are kept at most, and maxScanJobsPerAccount how
// many for one account. A running job is never evicted, so one account
// can't push out another's scan.
const (
	scanJobTTL            = time.Hour
	maxScanJobs           = 1000
	maxScanJobsPerAccount = 20
)

// scanJobs holds recent scans' jobs, by id.
var scanJobs = struct {
	sync.Mutex
	m map[string]*scanJob
}{m: map[string]*scanJob{}}

type scanJob struct {
	account string
	done    chan struct{}
	job     ScanJob
}

// newScanJob records a running recent scan for account. An account with
// a scan still running gets that job back (running is true) rather than a
// second one. When the table is full of running jobs, it refuses.
func newScanJob(account string) (j *scanJob, running bool, err error) {
	scanJobs.Lock()
	defer scanJobs.Unlock()
	now := time.Now()
	mine := 0
	for id, old := range scanJobs.m {
		if !old.job.Finished.IsZero() && now.Sub(old.job.Finished) > scanJobTTL {
			delete(scanJobs.m, id)
			continue
		}
		if old.account == account {
			if old.job.Finished.IsZero() {
				return old, true, nil
			}
			mine++
		}
	}
	// The oldest finished job, of this account (perAccount) or anyone's.
	evict := func(perAccount bool) bool {
		oldest := ""
		for id, old := range scanJobs.m {
			if old.job.Finished.IsZero() || (perAccount && old.account != account) {
				continue
			}
			if oldest == "" || old.job.Finished.Before(scanJobs.m[oldest].job.Finished) {
				oldest = id
			}
		}
		if oldest == "" {
			return false
		}
		delete(scanJobs.m, oldest)
		return true
	}
	for ; mine >= maxScanJobsPerAccount && evict(true); mine-- {
	}
	for len(scanJobs.m) >= maxScanJobs {
		if !evict(false) {
			return nil, false, ops.Errorf(ops.Unavailable, "too many share scans are running on this server; try again shortly")
		}
	}
	var b [8]byte
	_, _ = rand.Read(b[:])
	j = &scanJob{account: account, done: make(chan struct{}),
		job: ScanJob{ID: "scan-" + hex.EncodeToString(b[:]), Kind: "recent", State: "running", Started: now.UTC()}}
	scanJobs.m[j.job.ID] = j
	return j, false, nil
}

// finish records a recent scan's outcome.
func (j *scanJob) finish(message string, res *staging.ScanResult, err error) {
	scanJobs.Lock()
	if !j.job.Finished.IsZero() {
		scanJobs.Unlock() // already finished (a panic after the result)
		return
	}
	j.job.Finished = time.Now().UTC()
	switch {
	case err != nil:
		j.job.State, j.job.Error = "failed", err.Error()
	default:
		j.job.State, j.job.Message, j.job.Result = "done", message, res
	}
	scanJobs.Unlock()
	close(j.done)
}

// snapshot is the job as it stands.
func (j *scanJob) snapshot() ScanJob {
	scanJobs.Lock()
	defer scanJobs.Unlock()
	return j.job
}

// lookupScanJob finds account's recent scan job id.
func lookupScanJob(account, id string) *scanJob {
	scanJobs.Lock()
	defer scanJobs.Unlock()
	if j := scanJobs.m[id]; j != nil && j.account == account {
		return j
	}
	return nil
}

// replayJobID names a replay by when it was asked for.
func replayJobID(r staging.ReplayState) string {
	return fmt.Sprintf("replay-%d", r.Until.UnixNano())
}

// replayJob describes replay r as a job.
func replayJob(r staging.ReplayState, state string) ScanJob {
	facts, total, done := r.Progress()
	return ScanJob{ID: replayJobID(r), Kind: "replay", State: state, Replay: &r, Started: r.Until,
		Progress: &ScanProgress{Facts: facts, Total: total, Segments: len(r.Segments), SegmentsDone: done}}
}

var opScansCreate = &ops.Op[scansCreateIn, ScanJob]{
	Info: ops.Info{Name: "scans.create", Summary: "Start a share scan of new facts, or a replay of older memory (since); returns the job.",
		Kind: ops.Write, HTTP: ops.Route{Method: "POST", Path: "/v1/scans"}},
	Run: func(_ context.Context, c ops.Caller, in scansCreateIn) (ScanJob, error) {
		ws, err := sharingWorkspaceOf(c)
		if err != nil {
			return ScanJob{}, err
		}
		if in.Since != "" {
			return startReplayJob(c, ws, in)
		}
		if in.AutoShare {
			return ScanJob{}, ops.Errorf(ops.Invalid, "auto_share applies to a replay: pass it with since. A scan of new facts already shares what share-mode rules match")
		}
		if last := staging.LastEval(ws.Root()); time.Since(last) < manualScanInterval {
			// Turned away, so nothing is stored: the answer is the job.
			now := time.Now().UTC()
			return ScanJob{Kind: "recent", State: "done", Started: now, Finished: now,
				Message: fmt.Sprintf("A share scan ran at %s; scans run at most once a minute. Its results are in share_status.", last.Local().Format("15:04:05"))}, nil
		}
		j, running, err := newScanJob(c.User)
		if err != nil {
			return ScanJob{}, err
		}
		if running {
			return j.snapshot(), nil
		}
		scope := scopeOf(c)
		go func() {
			// A scan's panic must not take the server down, as the
			// sweeper and the replay runner guard the same work.
			defer func() {
				if r := recover(); r != nil {
					log.Printf("share scan for %s panicked: %v", c.User, r)
					j.finish("", nil, ops.Errorf(ops.Internal, "the share scan failed unexpectedly"))
				}
			}()
			res, err := staging.ScanWith(ws.Pub, scanLLM(), time.Time{}, "")
			if err != nil {
				j.finish("", nil, classifySharing(err))
				return
			}
			// staging.Scan takes the scan lock non-blocking and returns
			// an empty result if it loses it, which happens when the
			// server's sweep of this account is running. Don't report a
			// false "nothing to share": point at share_status.
			if staging.Backlog(ws.Root()) {
				// More is waiting: the server's sweeps take it up.
				noteWrite(scope)
			}
			if res.Empty() && sweeps.busy(ws.Root()) {
				j.finish("A share scan is already running (it started automatically after recent writes). Its nominations will land shortly — call share_status in a moment to see them.", nil, nil)
				return
			}
			j.finish("", &res, nil)
		}()
		return j.snapshot(), nil
	},
}

// startReplayJob is scans.create with since: it records the replay and
// starts its workers (see replayRunner), since a history takes far
// longer than one request. The replay only nominates unless AutoShare
// is set (see staging.ReplayState).
func startReplayJob(c ops.Caller, ws sharingWorkspace, in scansCreateIn) (ScanJob, error) {
	if sweepsOff() {
		return ScanJob{}, ops.Errorf(ops.Unavailable, "this server runs no background share scans (SHMEM_SCAN=off), so it can't replay history")
	}
	if c.Root == "" {
		// Replays run only for accounts with a root of their own (see
		// replayRunner.ensure), like the sweeps.
		return ScanJob{}, ops.Errorf(ops.Unavailable, "this account has no sharing workspace of its own on the server, so its history can't be replayed in the background")
	}
	var from time.Time
	if in.Since != "all" {
		t, err := parseTimeRef(in.Since)
		if err != nil {
			return ScanJob{}, ops.Wrap(ops.Invalid, fmt.Errorf("since: %w, or \"all\"", err))
		}
		from = t
	}
	if cur := staging.Replay(ws.Root()); cur != nil && !in.Replace {
		return ScanJob{}, ops.Errorf(ops.Conflict, "a replay is already under way (job %s); see GET /v1/scans/%s, or pass replace to start over", replayJobID(*cur), replayJobID(*cur))
	}
	r, err := staging.StartReplay(ws.Root(), ws.DBPath(), from, replayWorkers()*replaySegmentsPerWorker, in.AutoShare)
	if err != nil {
		return ScanJob{}, classifySharing(err)
	}
	replays.ensure(scopeOf(c))
	start := "the earliest memory"
	if !from.IsZero() {
		start = from.UTC().Format(time.RFC3339)
	}
	mode := "It only nominates: what a share-mode rule matches is staged for review, not shared (pass auto_share to share it without review). " +
		"Nominations land as each window finishes"
	if r.AutoShare {
		mode = "It auto-shares: what a share-mode rule matches is shared without review. Nominations and auto-shares land as each window finishes"
	}
	job := replayJob(r, "running")
	job.Message = fmt.Sprintf("Replaying memory from %s up to %s under the current share rules, in the background, a window at a time. "+
		"%s; share_status shows how far it has got.",
		start, r.Until.UTC().Format(time.RFC3339), mode)
	return job, nil
}

type scansGetIn struct {
	ID string `path:"id" json:"id"`
}

var opScansGet = &ops.Op[scansGetIn, ScanJob]{
	Info: ops.Info{Name: "scans.get", Summary: "A share scan's job: its state, progress and result.",
		Kind: ops.Read, HTTP: ops.Route{Method: "GET", Path: "/v1/scans/{id}"}},
	Run: func(_ context.Context, c ops.Caller, in scansGetIn) (ScanJob, error) {
		if c.User == "" {
			return ScanJob{}, ops.Wrap(ops.Unauthenticated, staging.ErrNoServer)
		}
		if strings.HasPrefix(in.ID, "replay-") {
			ws, err := workspaceOf(c)
			if err != nil {
				return ScanJob{}, err
			}
			if cur := staging.Replay(ws.Root()); cur != nil {
				if replayJobID(*cur) == in.ID {
					return replayJob(*cur, "running"), nil
				}
				return ScanJob{ID: in.ID, Kind: "replay", State: "superseded"}, nil
			}
			return ScanJob{ID: in.ID, Kind: "replay", State: "done"}, nil
		}
		if j := lookupScanJob(c.User, in.ID); j != nil {
			return j.snapshot(), nil
		}
		return ScanJob{}, ops.Errorf(ops.NotFound, "scan %s not found", in.ID)
	},
}

// --- distillations.create ---

// errNothingToDistill: no facts in the window asked for.
var errNothingToDistill = errors.New("No facts in the window — widen 'since'.")

type distillationsCreateIn struct {
	About   string `json:"about,omitempty"`
	Since   string `json:"since,omitempty"`
	Project string `json:"project,omitempty"`
	To      string `json:"to,omitempty"`
}

var opDistillationsCreate = &ops.Op[distillationsCreateIn, DistillResult]{
	Info: ops.Info{Name: "distillations.create", Summary: "Distill recent facts into one new private fact; nothing is shared.",
		Kind: ops.Write, HTTP: ops.Route{Method: "POST", Path: "/v1/distillations"}},
	Run: func(_ context.Context, c ops.Caller, in distillationsCreateIn) (DistillResult, error) {
		ws, err := sharingWorkspaceOf(c)
		if err != nil {
			return DistillResult{}, err
		}
		since := time.Now().Add(-4 * time.Hour)
		if in.Since != "" {
			if since, err = parseTimeRef(in.Since); err != nil {
				return DistillResult{}, ops.Wrap(ops.Invalid, fmt.Errorf("since: %w", err))
			}
		}
		project := in.Project
		facts, err := staging.GatherFacts(ws.DBPath(), since, 400, project, ws.Pub.ActorUser)
		if err != nil {
			return DistillResult{}, classifySharing(err)
		}
		if len(facts) == 0 {
			return DistillResult{}, ops.Wrap(ops.Invalid, errNothingToDistill)
		}
		// Never-criteria ride into the distillation as strict omissions.
		// A distillation has no target of its own (sharing picks it
		// afterward), so unless the caller names one, omit anything ANY
		// configured project forbids: the distilled fact could ship to
		// any of them.
		var omissions []string
		if cfg, cerr := staging.LoadRulesConfigFor(ws.Pub); cerr == nil {
			var targets []string
			if in.To != "" {
				targets = []string{in.To}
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
		title, body, err := distill.Distill(scanLLM(), facts, in.About, omissions)
		if err != nil {
			return DistillResult{}, classifySharing(err)
		}
		content := "# " + title + "\n\n" + body
		if len(content) > MaxFactSize {
			return DistillResult{}, ops.Errorf(ops.Invalid, "distilled fact too large: %d bytes (max %d)", len(content), MaxFactSize)
		}
		var srcIDs []string
		for _, f := range facts {
			srcIDs = append(srcIDs, string(f.ID))
		}
		meta := map[string]string{"distilled_from": strings.Join(srcIDs, ",")}
		// Written from one session, it belongs to that session; the facts
		// gathered can also span several, and then it belongs to none.
		if s := sharing.CommonSession(facts); s != "" {
			meta["session_id"] = s
		}
		id, err := ws.Pub.MintFact(content, project, meta, time.Time{})
		if err != nil {
			return DistillResult{}, classifySharing(err)
		}
		return DistillResult{FactID: string(id), Sources: len(srcIDs), Content: content}, nil
	},
}

// --- shares.create / shares.delete ---

type sharesCreateIn struct {
	NominationID  string   `json:"nomination_id,omitempty"`
	FactIDs       []string `json:"fact_ids,omitempty"`
	To            string   `json:"to,omitempty"`
	EditedContent string   `json:"edited_content,omitempty"`
}

var opSharesCreate = &ops.Op[sharesCreateIn, ShareResult]{
	Info: ops.Info{Name: "shares.create", Summary: "Share facts, or a nomination, into a target project.",
		Kind: ops.Write, HTTP: ops.Route{Method: "POST", Path: "/v1/shares"}},
	Run: func(_ context.Context, c ops.Caller, in sharesCreateIn) (ShareResult, error) {
		ws, err := sharingWorkspaceOf(c)
		if err != nil {
			return ShareResult{}, err
		}
		p := ws.Pub
		// The default project is the absence of a membership: nothing to
		// share into. Refused before anything is minted or sent.
		if in.To != "" {
			if err := projects.ShareTargetError(p.OwnTarget(in.To)); err != nil {
				return ShareResult{}, ops.Wrap(ops.Invalid, err)
			}
		}
		ids := in.FactIDs
		preAimed := ""
		if in.NominationID != "" {
			resolved, target, err := staging.ResolveNominationID(p.Root, in.NominationID)
			if err != nil {
				return ShareResult{}, classifySharing(err)
			}
			if err := staging.RefuseReadNomination(p, in.NominationID); err != nil {
				return ShareResult{}, classifySharing(err)
			}
			ids, preAimed = resolved, target
			// A nominated span ships its tool calls as its rule says;
			// fact ids shared directly ship as written.
			p.CollapseTools = staging.NominationCollapsesTools(p.Root, in.NominationID)
			p.ScrubPaths = true
		}
		if len(ids) == 0 {
			return ShareResult{}, ops.Errorf(ops.Invalid, "nothing to share: pass nomination_id or fact_ids")
		}
		// The originally-nominated ids, kept for nomination resolution:
		// an edit below replaces ids with a freshly minted id that no
		// pending nomination references.
		sourceIDs := append([]string(nil), ids...)

		// The conversation is the editor: edited content mints a new
		// fact and that is what ships. The original stays private.
		minted := ""
		if in.EditedContent != "" {
			if len(in.EditedContent) > MaxFactSize {
				return ShareResult{}, ops.Errorf(ops.Invalid, "edited_content too large: %d bytes (max %d)", len(in.EditedContent), MaxFactSize)
			}
			facts, err := p.LoadFacts(ids)
			if err != nil {
				return ShareResult{}, classifySharing(err)
			}
			// Refused before an edit of a read mints a copy that no
			// longer carries the label.
			if err := sharing.RefuseReads(facts); err != nil {
				return ShareResult{}, classifySharing(err)
			}
			// An edit that changed nothing ships the fact itself: a copy
			// would be a duplicate under a new id.
			if len(facts) > 1 || strings.TrimSpace(in.EditedContent) != strings.TrimSpace(facts[0].Content) {
				// The edit ships as one new fact, the facts it was
				// written from its provenance (distilled_from). An edit
				// of one fact also names that fact (sharing.MetaEditedFrom),
				// so the fact links to the copy that shipped in its place.
				from := editProvenance(facts)
				var original string
				if len(facts) == 1 {
					original = p.EditedFrom(facts[0])
					if facts[0].Metadata["distilled_from"] == "" {
						// A fact written as itself, or a filter-redacted
						// copy of one: the revision is of the original.
						from = []string{original}
					}
				}
				meta := map[string]string{"distilled_from": strings.Join(from, ",")}
				if original != "" {
					meta[sharing.MetaEditedFrom] = original
				}
				// The copy keeps its place in the session: the original's
				// session and time, as a redacted copy does.
				placed := facts
				if original != "" && original != string(facts[0].ID) {
					if orig, err := p.LoadFacts([]string{original}); err == nil {
						placed = orig
					}
				}
				var at time.Time
				if s := sharing.CommonSession(placed); s != "" {
					meta["session_id"] = s
					at = sharing.LastInSession(placed).Timestamp
				}
				newID, err := p.MintFact(in.EditedContent, revisionProject(p, facts[0]), meta, at)
				if err != nil {
					return ShareResult{}, classifySharing(err)
				}
				minted = string(newID)
				ids = []string{minted}
			}
		}

		target := in.To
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
			return ShareResult{}, ops.Wrap(ops.Invalid, terr)
		}
		res, err := p.Share(ids, target)
		if err != nil {
			// A failed share must leave no residue: delete the fact
			// minted from edited_content, through the sync layer.
			if minted != "" {
				_, _ = DeleteMemory(llm.NewMockLLM(), ws.Scope, []string{minted})
			}
			return ShareResult{}, classifySharing(err)
		}
		// Resolve nominations covering what was shared: by the
		// nomination's id, or by the ORIGINAL source ids, not the
		// minted one, which no nomination references.
		placed := staging.Placement{
			FactIDs: res.FactIDs, Target: res.Target,
			ActorUser: p.ActorUser, ActorAgent: p.ActorAgent,
		}
		if in.NominationID != "" {
			staging.ResolveNomination(p.Root, in.NominationID, placed)
		} else {
			for _, id := range sourceIDs {
				staging.ResolveNomination(p.Root, id, placed, target)
			}
		}
		return ShareResult{FactIDs: res.FactIDs, Snippet: res.Snippet, Target: res.Target,
			RedactionNotes: res.RedactionNotes, GrantWarning: res.GrantWarning}, nil
	},
}

type sharesDeleteIn struct {
	// ID is the shared fact, or the nomination (n-…) whose share to undo.
	ID string `path:"id" json:"fact_id"`
	// From is a target project, or "all" (the default).
	From     string `query:"from" json:"from,omitempty"`
	OnlyThis bool   `query:"only_this" json:"only_this,omitempty"`
	Restage  bool   `query:"restage" json:"restage,omitempty"`
}

// Unshare is what an unshare did, and its outcome in words.
type Unshare struct {
	UnshareResult
	Message string `json:"message"`
}

var opSharesDelete = &ops.Op[sharesDeleteIn, Unshare]{
	Info: ops.Info{Name: "shares.delete", Summary: "Retract a shared fact (its span, unless only_this), or a nomination's share.",
		Kind: ops.Write, HTTP: ops.Route{Method: "DELETE", Path: "/v1/shares/{id}"}},
	Run: func(_ context.Context, c ops.Caller, in sharesDeleteIn) (Unshare, error) {
		ws, err := workspaceOf(c)
		if err != nil {
			return Unshare{}, err
		}
		nomID := ""
		if in.Restage && !strings.HasPrefix(in.ID, "n-") {
			return Unshare{}, ops.Errorf(ops.Invalid, "restage applies only to a nomination id (n-…)")
		}
		if strings.HasPrefix(in.ID, "n-") {
			nomID = in.ID
			fact, err := sharedFactOf(ws.Root(), in.ID)
			if err != nil {
				return Unshare{}, classifySharing(err)
			}
			if fact == "" {
				return Unshare{}, ops.Errorf(ops.Conflict, "%s hasn't been shared; nothing to unshare", in.ID)
			}
			in.ID = fact
		}
		p := ws.Pub
		memberships, err := p.SharesOf(in.ID)
		if err != nil {
			return Unshare{}, classifySharing(err)
		}
		// Undoing a nomination's share from one named space: the share
		// filed its facts there even when that project is shared with no
		// one (SharesOf leaves such projects out), and the undo takes
		// them out again, so the store is as it was.
		filed := false
		if in.Restage && nomID != "" && in.From != "" && in.From != "all" {
			from := p.OwnTarget(in.From)
			if _, _, foreign := permissions.ParseProjectRef(from); !foreign && !slices.ContainsFunc(memberships, func(m store.Membership) bool { return m.Project == from }) {
				if placed, err := p.PlacedIn(in.ID, from); err != nil {
					return Unshare{}, classifySharing(err)
				} else if placed {
					filed = true
					memberships = append(memberships, store.Membership{FactID: types.FactID(in.ID), Project: from})
				}
			}
		}
		if len(memberships) == 0 {
			if in.Restage && nomID != "" {
				// Already retracted: only the return to review is left.
				if err := staging.Restage(p.Root, nomID); err != nil {
					return Unshare{}, classifySharing(err)
				}
				refixReadNominations(ws)
				return Unshare{UnshareResult: UnshareResult{Restaged: true},
					Message: fmt.Sprintf("Nothing of %s is shared anywhere; it is back in review.", nomID)}, nil
			}
			return Unshare{}, ops.Errorf(ops.NotFound, "%s is not currently shared anywhere", in.ID)
		}
		in.From = p.OwnTarget(in.From)
		var targets []string
		for _, m := range memberships {
			if in.From == "" || in.From == "all" || in.From == m.Project {
				targets = append(targets, m.Project)
			}
		}
		if len(targets) == 0 {
			return Unshare{}, ops.Errorf(ops.NotFound, "%s is not in %s", in.ID, in.From)
		}
		total := 0
		var done, failed, remains []string
		var firstErr error
		for _, target := range targets {
			ids := []string{in.ID}
			if !in.OnlyThis {
				if filed && target == p.OwnTarget(in.From) {
					ids = p.PlacedSpan(in.ID, target)
				} else {
					ids = p.SpanOf(in.ID, target)
				}
			}
			res, err := p.Unshare(ids, target)
			if err != nil {
				// Don't abandon the whole retraction on one target's
				// failure: record it, keep going, and report what
				// actually succeeded.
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
			return Unshare{}, classifySharing(firstErr)
		}
		note := ""
		if len(remains) > 0 && (in.From != "" && in.From != "all") {
			note = fmt.Sprintf(" NOTE: still visible in %s.", strings.Join(remains, ", "))
		}
		if len(failed) > 0 {
			note += " FAILED to unshare from: " + strings.Join(failed, "; ") + "."
		}
		restaged := false
		if in.Restage && nomID != "" {
			// Back to review only when the spaces asked for no longer
			// hold what it placed.
			stillIn := len(failed) > 0
			if left, err := p.SharesOf(in.ID); err != nil {
				stillIn = true
			} else {
				for _, m := range left {
					stillIn = stillIn || slices.Contains(targets, m.Project)
				}
			}
			if filed {
				if placed, err := p.PlacedIn(in.ID, in.From); err != nil || placed {
					stillIn = true
				}
			}
			if stillIn {
				note += " The nomination stays shared: what it placed is still in a space it was unshared from."
			} else if err := staging.Restage(p.Root, nomID); err != nil {
				note += " Could not return the nomination to review: " + err.Error() + "."
			} else {
				restaged = true
				refixReadNominations(ws)
				note += " " + nomID + " is back in review."
			}
		}
		return Unshare{
			UnshareResult: UnshareResult{Unshared: total, From: done, Failed: failed, RemainsIn: remains, Restaged: restaged},
			Message: fmt.Sprintf("Unshared %d fact(s) from %s. Replicas drop them on next sync; the retraction is on the record.%s",
				total, strings.Join(done, ", "), note),
		}, nil
	},
}

// --- share_updates.take ---

// ShareUpdates is what share scans produced since the account last
// took its updates.
type ShareUpdates struct {
	AutoShared  []shareUpdate `json:"auto_shared"`
	Nominations []shareUpdate `json:"nominations"`
}

var opShareUpdatesTake = &ops.Op[struct{}, ShareUpdates]{
	Info: ops.Info{Name: "share_updates.take", Summary: "What share scans produced since the last take; each update is returned once.",
		Kind: ops.Write, HTTP: ops.Route{Method: "POST", Path: "/v1/share-updates"}},
	Run: func(_ context.Context, c ops.Caller, _ struct{}) (ShareUpdates, error) {
		ws, err := sharingWorkspaceOf(c)
		if err != nil {
			return ShareUpdates{}, err
		}
		d := takeShareUpdates(ws.Root())
		return ShareUpdates{AutoShared: shareUpdatesOf(d.AutoShared), Nominations: shareUpdatesOf(d.Drafts)}, nil
	},
}

// --- nominations.forget / nominations.retarget ---

type nominationsForgetIn struct {
	NominationIDs    []string `json:"nomination_ids,omitempty"`
	All              bool     `json:"all,omitempty"`
	IncludeDiscarded bool     `json:"include_discarded,omitempty"`
	DryRun           bool     `json:"dry_run,omitempty"`
}

var opNominationsForget = &ops.Op[nominationsForgetIn, staging.ForgetResult]{
	Info: ops.Info{Name: "nominations.forget", Summary: "Remove nominations from review without a decision, so a scan may nominate their facts again.",
		Kind: ops.Write, HTTP: ops.Route{Method: "POST", Path: "/v1/nominations/forget"}},
	Run: func(_ context.Context, c ops.Caller, in nominationsForgetIn) (staging.ForgetResult, error) {
		ws, err := workspaceOf(c)
		if err != nil {
			return staging.ForgetResult{}, err
		}
		res, err := staging.Forget(ws.Pub, staging.ForgetRequest{
			IDs: in.NominationIDs, All: in.All, Discarded: in.IncludeDiscarded, DryRun: in.DryRun,
		})
		return res, classifySharing(err)
	},
}

type nominationsRetargetIn struct {
	ID string `path:"id" json:"nomination_id"`
	// To is the new target; empty returns it to its own.
	To string `json:"to"`
}

var opNominationsRetarget = &ops.Op[nominationsRetargetIn, staging.RetargetResult]{
	Info: ops.Info{Name: "nominations.retarget", Summary: "Aim a nomination at another target, or back at its own.",
		Kind: ops.Write, HTTP: ops.Route{Method: "POST", Path: "/v1/nominations/{id}/retarget"}},
	Run: func(_ context.Context, c ops.Caller, in nominationsRetargetIn) (staging.RetargetResult, error) {
		ws, err := sharingWorkspaceOf(c)
		if err != nil {
			return staging.RetargetResult{}, err
		}
		p := ws.Pub
		to := strings.TrimSpace(in.To)
		if to != "" {
			to = p.OwnTarget(to)
			if err := projects.ShareTargetError(to); err != nil {
				return staging.RetargetResult{}, ops.Wrap(ops.Invalid, err)
			}
			if chk := p.TargetResolver().Check(to); chk.Status == sharing.TargetUnknown {
				return staging.RetargetResult{}, ops.Errorf(ops.Invalid, "unknown target %s — %s", to, chk.Hint())
			}
		}
		def := ""
		if cfg, cerr := staging.LoadRulesConfigFor(p); cerr == nil {
			def = cfg.DefaultTarget()
		}
		res, err := staging.Retarget(p.Root, in.ID, to, def, p.OwnTarget, p.ActorUser, p.ActorAgent)
		return res, classifySharing(err)
	},
}

// --- share_history.import ---

type shareHistoryImportIn struct {
	Discards []staging.Item `json:"discards,omitempty"`
	Pending  []staging.Item `json:"pending,omitempty"`
	Shares   []shares.Entry `json:"shares,omitempty"`
}

// ShareHistoryImport counts what an import recorded, of what it was given.
type ShareHistoryImport struct {
	Discards      int `json:"discards"`
	DiscardsGiven int `json:"discards_given"`
	Pending       int `json:"pending"`
	PendingGiven  int `json:"pending_given"`
	Shares        int `json:"shares"`
	SharesGiven   int `json:"shares_given"`
}

var opShareHistoryImport = &ops.Op[shareHistoryImportIn, ShareHistoryImport]{
	Info: ops.Info{Name: "share_history.import", Summary: "Record sharing history from another of the account's workspaces (a client moving its sharing to the server).",
		Kind: ops.Write, HTTP: ops.Route{Method: "POST", Path: "/v1/share-history/import"}},
	Run: func(_ context.Context, c ops.Caller, in shareHistoryImportIn) (ShareHistoryImport, error) {
		ws, err := workspaceOf(c)
		if err != nil {
			return ShareHistoryImport{}, err
		}
		out := ShareHistoryImport{DiscardsGiven: len(in.Discards), PendingGiven: len(in.Pending), SharesGiven: len(in.Shares)}
		if out.Discards, err = staging.ImportDiscards(ws.Root(), in.Discards); err != nil {
			return ShareHistoryImport{}, classifySharing(err)
		}
		pending, err := heldHere(ws, in.Pending)
		if err != nil {
			return ShareHistoryImport{}, classifySharing(err)
		}
		if out.Pending, err = staging.ImportPending(ws.Root(), pending); err != nil {
			return ShareHistoryImport{}, classifySharing(err)
		}
		if out.Pending > 0 {
			refixReadNominations(ws) // the import reopened the reads pass
		}
		if out.Shares, err = importShares(ws.Root(), in.Shares); err != nil {
			return ShareHistoryImport{}, classifySharing(err)
		}
		if _, err := staging.SettleShared(ws.Root(), in.Shares); err != nil {
			return ShareHistoryImport{}, classifySharing(err)
		}
		return out, nil
	},
}

// --- project_grants.create / project_grants.delete ---

// errSharingNeedsAuth refuses the project-grant operations to a caller
// with no account.
var errSharingNeedsAuth = ops.Errorf(ops.Unauthenticated, "sharing requires authenticated access")

type projectGrantsCreateIn struct {
	Project    string `path:"project" json:"project"`
	Group      string `json:"group"`
	Permission string `json:"permission"`
}

// ProjectGrant is a group's access to a project.
type ProjectGrant struct {
	Project    string `json:"project"`
	Group      string `json:"group"`
	Permission string `json:"permission"`
}

var opProjectGrantsCreate = &ops.Op[projectGrantsCreateIn, ProjectGrant]{
	Info: ops.Info{Name: "project_grants.create", Summary: "Grant a group read (r) or read-write (rw) access to one of the account's named projects.",
		Kind: ops.Write, HTTP: ops.Route{Method: "POST", Path: "/v1/projects/{project}/grants"}},
	Run: func(_ context.Context, c ops.Caller, in projectGrantsCreateIn) (ProjectGrant, error) {
		if c.User == "" {
			return ProjectGrant{}, errSharingNeedsAuth
		}
		// The default project holds everything captured outside a
		// project, so one grant would open the whole capture stream to a
		// group. Only named projects are shared.
		if projects.IsDefault(in.Project) {
			return ProjectGrant{}, ops.Errorf(ops.Invalid, "the default project can't be shared: it holds everything captured outside a project. Create a project for what you want to share (create_project), then share that")
		}
		projectPath, err := projectDir(c.Root, in.Project)
		if err != nil {
			return ProjectGrant{}, ops.Wrap(ops.Invalid, err)
		}
		if _, err := os.Stat(projectPath); os.IsNotExist(err) {
			return ProjectGrant{}, ops.Errorf(ops.NotFound, "project %q not found", in.Project)
		}
		if err := permissions.ShareProject(serverRoot, projectPath, c.User, c.User, in.Group, in.Permission); err != nil {
			return ProjectGrant{}, classifySharing(err)
		}
		return ProjectGrant{Project: in.Project, Group: permissions.OwnGroup(c.User, in.Group), Permission: in.Permission}, nil
	},
}

type projectGrantsDeleteIn struct {
	Project string `path:"project" json:"project"`
	// Group removes only this group's grant; empty removes them all.
	Group string `query:"group" json:"group,omitempty"`
}

// ProjectGrantsRemoved names the project whose grants were removed.
type ProjectGrantsRemoved struct {
	Project string `json:"project"`
}

// opProjectGrantsDelete is idempotent: a project with no grants to remove
// (or none at all) answers the same as one whose grants it removed.
var opProjectGrantsDelete = &ops.Op[projectGrantsDeleteIn, ProjectGrantsRemoved]{
	Info: ops.Info{Name: "project_grants.delete", Summary: "Revoke a group's access to one of the account's projects, or every group's.",
		Kind: ops.Write, HTTP: ops.Route{Method: "DELETE", Path: "/v1/projects/{project}/grants"}},
	Run: func(_ context.Context, c ops.Caller, in projectGrantsDeleteIn) (ProjectGrantsRemoved, error) {
		if c.User == "" {
			return ProjectGrantsRemoved{}, errSharingNeedsAuth
		}
		projectName := projects.DisplayName(in.Project)
		projectPath, err := existingProjectDir(c.Root, projectName)
		if err != nil {
			return ProjectGrantsRemoved{}, ops.Wrap(ops.Invalid, err)
		}
		if err := permissions.UnshareProject(projectPath, c.User, c.User, in.Group); err != nil {
			return ProjectGrantsRemoved{}, classifySharing(err)
		}
		return ProjectGrantsRemoved{Project: projectName}, nil
	},
}

// --- shared_projects.list ---

// SharedProject is a project another account shared with the caller
// through one of their groups.
type SharedProject struct {
	Project     string `json:"project"` // owner/name
	Group       string `json:"group"`
	Permissions string `json:"permissions"`
	// Facts counts the project's facts this machine holds a copy of,
	// for a caller on the machine itself, which isn't told the grant.
	Facts int `json:"facts,omitempty"`
}

// SharedProjects lists the projects shared with the caller.
type SharedProjects struct {
	// Grouped is false when the caller is in no group, so nothing can
	// be shared with them.
	Grouped  bool            `json:"grouped"`
	Projects []SharedProject `json:"projects"`
	// Unreadable counts projects the server couldn't read; a listing
	// with any is incomplete.
	Unreadable int `json:"unreadable,omitempty"`
}

var opSharedProjectsList = &ops.Op[struct{}, SharedProjects]{
	Info: ops.Info{Name: "shared_projects.list", Summary: "Projects others have shared with the caller through their groups.",
		Kind: ops.Read, HTTP: ops.Route{Method: "GET", Path: "/v1/shared-projects"}},
	Run: func(_ context.Context, c ops.Caller, _ struct{}) (SharedProjects, error) {
		if c.User == "" {
			return localSharedProjects(scopeOf(c))
		}
		reg := userRegistry.Load()
		if reg == nil {
			return SharedProjects{}, ops.Errorf(ops.Unavailable, "permissions not configured on this server")
		}
		// Every group the caller is a member of, and the ones they own.
		_, memberGroups, _, err := permissions.ListGroupsForUser(serverRoot, c.User)
		if err != nil {
			return SharedProjects{}, classifySharing(err)
		}
		ownedGroups, _, _, _ := permissions.ListGroupsForUser(serverRoot, c.User)
		allGroups := append(ownedGroups, memberGroups...)
		out := SharedProjects{Projects: []SharedProject{}}
		if len(allGroups) == 0 {
			return out, nil
		}
		out.Grouped = true
		grants, unreadable := sharedProjectGrants(reg, c.User, allGroups)
		for _, g := range grants {
			out.Projects = append(out.Projects, SharedProject{Project: g.Ref, Group: g.Group, Permissions: g.Perms})
		}
		out.Unreadable = unreadable
		return out, nil
	},
}

// localSharedProjects answers this machine's own user: the shared
// projects its store holds copies of, which sync pulled through the
// account's grants.
func localSharedProjects(scope RequestScope) (SharedProjects, error) {
	counts, err := scopedFactCounts(scope)
	if err != nil {
		return SharedProjects{}, classifySharing(err)
	}
	out := SharedProjects{Projects: []SharedProject{}}
	for name, n := range counts {
		if projects.IsSharedSpace(name) {
			out.Projects = append(out.Projects, SharedProject{Project: name, Facts: n})
		}
	}
	sort.Slice(out.Projects, func(i, j int) bool { return out.Projects[i].Project < out.Projects[j].Project })
	out.Grouped = len(out.Projects) > 0
	return out, nil
}

// sharedProjectsText is list_shared_projects' text, from the listing.
func sharedProjectsText(l SharedProjects) string {
	if !l.Grouped {
		return "No shared projects (not a member of any groups)."
	}
	var lines []string
	for _, p := range l.Projects {
		lines = append(lines, fmt.Sprintf("  %s (group=%s, perms=%s)", p.Project, p.Group, p.Permissions))
	}
	result := "Projects shared with you:\n" + strings.Join(lines, "\n")
	if len(lines) == 0 {
		result = "No projects shared with you."
	}
	if l.Unreadable > 0 {
		// Clients drop copies of spaces missing from a complete
		// listing, so a partial one must say so.
		result += "\n" + fmt.Sprintf(remotedb.IncompleteListingFormat, l.Unreadable)
	}
	return result
}

// scanToolWait is how long scan_shares waits on a scan of new facts
// before answering that it's still running.
const scanToolWait = 50 * time.Second

// waitScanJob waits up to d for account's recent scan job to finish, and
// returns it as it stands and whether it finished.
func waitScanJob(ctx context.Context, account string, job ScanJob, d time.Duration) (ScanJob, bool) {
	j := lookupScanJob(account, job.ID)
	if j == nil {
		return job, job.State != "running"
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-j.done:
	case <-t.C:
	case <-ctx.Done():
	}
	snap := j.snapshot()
	return snap, snap.State != "running"
}
