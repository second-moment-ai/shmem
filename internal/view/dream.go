package view

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/types"
)

// The history-aware view (v2) keeps the v1 row/exception layout but
// changes what feeds a row's text and how it is written:
//
//   - Episodes, not batch notes. Each session is digested once, whole,
//     by the cheap model: what was asked, what was done, how it ended and
//     why. A session read in parts is re-digested with its earlier digest
//     in view, so a digest always covers the session to date.
//   - Re-dream, don't fold. A row is rewritten from its full history
//     (every episode routed to it, oldest first, with outcomes, plus its
//     verbatim exceptions) by the dream model, when its history has grown
//     by a fraction since the last rewrite. Geometric triggers keep the
//     total work near-linear in the history. When the history exceeds
//     DreamChars, the row is folded instead: current text plus the new
//     episodes, which is the myopic update v1 does.
//   - A lesson layer. After rows are rewritten, a lesson:global row per
//     project is written from all the rows: standing preferences of people
//     and organizations across projects, and lessons that recur across
//     task families. Read returns lesson rows with every result.

// notesPerEpisode caps the sessionless facts batched into one episode.
const notesPerEpisode = 20

// lessonKey is the lesson layer's row; conductKey its row of hazards in
// the agent's own conduct.
const (
	lessonKey  = "lesson:global"
	conductKey = "lesson:conduct"
)

// dreamStatePrefix names the view_state entry holding how many episodes
// a row had when it was last rewritten.
const dreamStatePrefix = "dream\x1f"

// lessonState holds how many row rewrites the lesson layer has seen.
const lessonState = "lessons"

// V2 defaults.
const (
	defaultEpisodeChars = 60000
	defaultDreamChars   = 400000
	defaultDreamGrowth  = 0.5
	defaultRowWords     = 350
	defaultLessonWords  = 900
	defaultDrillChars   = 80000
)

// Drilling: how many of a row's passing and failing sessions a rewrite
// quotes raw records from, and the shortest a quoted record is clipped to.
const (
	drillPasses    = 3
	drillFailures  = 5
	drillMinRecord = 1200
	evidenceCap    = 6
	// endRecords is how many of a session's last records its episode
	// keeps as how it ended.
	endRecords = 2
	// drillMaxEpisodes bounds the project: and org: rows drilled: those
	// that gather one kind of work, not a whole workspace.
	drillMaxEpisodes = 80
)

// drillable reports whether a row's rewrite may quote raw records: a task
// family, or a project or organization small enough to be one line of
// work. Project and org rows gather the same sessions whatever family
// they were assigned, so a comparison split across two families still
// happens on them.
func drillable(h *rowHistory) bool {
	kind, _, _ := strings.Cut(h.key, ":")
	switch kind {
	case "task":
		return true
	case "project", "org":
		return len(h.episodes) <= drillMaxEpisodes
	}
	return false
}

func (o Options) v2Defaults() Options {
	if o.EpisodeChars <= 0 {
		o.EpisodeChars = defaultEpisodeChars
	}
	if o.DreamChars <= 0 {
		o.DreamChars = defaultDreamChars
	}
	if o.DreamGrowth <= 0 {
		o.DreamGrowth = defaultDreamGrowth
	}
	if o.RowWords <= 0 {
		o.RowWords = defaultRowWords
	}
	if o.LessonWords <= 0 {
		o.LessonWords = defaultLessonWords
	}
	if o.DrillChars == 0 {
		o.DrillChars = defaultDrillChars
	}
	return o
}

func (m *Maintainer) dreamLLM() llm.LLM {
	if m.Opt.DreamLLM != nil {
		return m.Opt.DreamLLM
	}
	return m.LLM
}

// sessionGroup is one session's records in a window.
type sessionGroup struct {
	project string
	session string
	recs    []batchRecord
}

func (g *sessionGroup) chars() int {
	n := 0
	for _, r := range g.recs {
		n += recordChars(r)
	}
	return n
}

// UpdateV2 reads the facts that arrived since the cursor, digests their
// sessions into episodes, and rewrites the rows whose history has grown
// enough, then the lesson layer.
func (m *Maintainer) UpdateV2(ctx context.Context) (st Stats, err error) {
	m.Opt = m.Opt.v2Defaults()
	cursor, err := m.Cursor()
	if err != nil {
		return st, err
	}
	touched := map[[2]string]bool{}
	defer func() {
		st.Rows = len(touched)
		st.Cursor = cursor
	}()
	keys, err := m.keysByProject()
	if err != nil {
		return st, err
	}
	cutoff := m.Opt.Now().Add(-m.Opt.Settle)
	for {
		if err := ctx.Err(); err != nil {
			return st, err
		}
		facts, seqs, next, err := m.Store.FactsReceivedAfter(cursor, 0, time.Time{}, time.Time{}, m.Opt.WindowFacts, "")
		if err != nil {
			return st, err
		}
		if len(facts) == 0 {
			cursor = next
			break
		}
		var window []types.Fact
		windowEnd := next
		for i, f := range facts {
			if m.Opt.Settle > 0 && f.Timestamp.After(cutoff) {
				st.Held = true
				windowEnd = seqs[i] - 1
				break
			}
			window = append(window, f)
		}
		if windowEnd < cursor {
			windowEnd = cursor
		}
		st.Facts += len(window)
		groups := groupSessions(window)
		st.Batches += m.assignFamilies(groups, keys)
		eps, updates, calls, failed := m.digest(ctx, groups, keys)
		st.Batches += calls
		st.Failed += failed
		eps, updates = m.consolidateKeys(eps, updates, keys)
		for _, u := range updates {
			st.Exceptions += len(u.Exceptions)
			touched[[2]string{u.Project, u.Key}] = true
			if !containsKey(keys[u.Project], u.Key) {
				keys[u.Project] = append(keys[u.Project], u.Key)
			}
		}
		st.Notes += len(eps)
		if err := m.Store.PutViewEpisodes(eps, updates, map[string]string{cursorState: strconv.FormatInt(windowEnd, 10)}); err != nil {
			return st, err
		}
		cursor = windowEnd
		m.Opt.Log("view: read %d facts (cursor %d), %d episodes, %d calls, %d rows touched", st.Facts, cursor, len(eps), st.Batches, len(touched))

		rc, err := m.recluster(ctx, false)
		st.Batches += rc
		if err != nil {
			return st, err
		}
		n, err := m.dreamDue(ctx, false)
		st.Merges += n
		if err != nil {
			return st, err
		}
		if st.Held || len(facts) < m.Opt.WindowFacts || (m.Opt.MaxFacts > 0 && st.Facts >= m.Opt.MaxFacts) {
			break
		}
	}
	if st.Facts > 0 {
		// The run's last word on families: every session at once.
		calls, err := m.recluster(ctx, true)
		st.Batches += calls
		if err != nil {
			return st, err
		}
		if calls > 0 && !m.Opt.Flush {
			n, err := m.dreamDue(ctx, false)
			st.Merges += n
			if err != nil {
				return st, err
			}
		}
	}
	if m.Opt.Flush {
		n, err := m.dreamDue(ctx, true)
		st.Merges += n
		if err != nil {
			return st, err
		}
	}
	return st, nil
}

// groupSessions groups a window's facts by project and session, in order
// of first appearance.
func groupSessions(facts []types.Fact) []*sessionGroup {
	var out []*sessionGroup
	index := map[[2]string]*sessionGroup{}
	noteCount := map[[2]string]int{}
	noteID := map[[2]string]string{}
	for _, f := range facts {
		if f.Metadata["kind"] == "share-event" || strings.TrimSpace(f.Content) == "" {
			continue
		}
		session := f.Metadata["session_id"]
		if session == "" {
			// Facts outside a session (added notes, imports) are
			// separate notes, not a conversation: batch consecutive
			// ones of the same source in small groups.
			src := f.Metadata["project"]
			if src == "" {
				src = f.Timestamp.UTC().Format("2006-01-02")
			}
			nk := [2]string{f.Project, src}
			if noteCount[nk] == 0 || noteCount[nk] >= notesPerEpisode {
				// Named by its first fact, so a batch in a later
				// window never continues this one.
				noteID[nk] = fmt.Sprintf("notes-%s-%s", src, f.ID)
				noteCount[nk] = 0
			}
			noteCount[nk]++
			session = noteID[nk]
		}
		k := [2]string{f.Project, session}
		g, ok := index[k]
		if !ok {
			g = &sessionGroup{project: f.Project, session: session}
			index[k] = g
			out = append(out, g)
		}
		g.recs = append(g.recs, batchRecord{fact: f, session: shortSession(session)})
	}
	return out
}

// episodeJob is one chain of episode calls: either several small
// sessions packed into one call, or one large session read in parts,
// each part seeing the digest of the parts before it.
type episodeJob struct {
	project string
	parts   [][]*sessionGroup
}

// planEpisodes packs small sessions of a project into shared calls and
// splits sessions larger than EpisodeChars into sequential parts.
func (m *Maintainer) planEpisodes(groups []*sessionGroup) []episodeJob {
	var jobs []episodeJob
	open := map[string]int{} // project -> its open packed job
	size := map[int]int{}
	for _, g := range groups {
		c := g.chars()
		if c > m.Opt.EpisodeChars {
			job := episodeJob{project: g.project}
			var cur []batchRecord
			n := 0
			for _, r := range g.recs {
				rc := recordChars(r)
				if len(cur) > 0 && n+rc > m.Opt.EpisodeChars {
					job.parts = append(job.parts, []*sessionGroup{{project: g.project, session: g.session, recs: cur}})
					cur, n = nil, 0
				}
				cur = append(cur, r)
				n += rc
			}
			if len(cur) > 0 {
				job.parts = append(job.parts, []*sessionGroup{{project: g.project, session: g.session, recs: cur}})
			}
			jobs = append(jobs, job)
			continue
		}
		i, ok := open[g.project]
		if !ok || size[i]+c > m.Opt.EpisodeChars || len(jobs[i].parts[0]) >= 12 {
			jobs = append(jobs, episodeJob{project: g.project, parts: [][]*sessionGroup{nil}})
			i = len(jobs) - 1
			open[g.project] = i
		}
		jobs[i].parts[0] = append(jobs[i].parts[0], g)
		size[i] += c
	}
	return jobs
}

// digest runs the episode calls for a window's sessions, Concurrency at a
// time, and returns the episodes and the row updates (exceptions and
// sources) they carry.
func (m *Maintainer) digest(ctx context.Context, groups []*sessionGroup, keys map[string][]string) ([]store.ViewEpisode, []store.ViewUpdate, int, int) {
	jobs := m.planEpisodes(groups)
	type result struct {
		eps     []store.ViewEpisode
		updates []store.ViewUpdate
		calls   int
		failed  int
	}
	results := make([]result, len(jobs))
	sem := make(chan struct{}, m.Opt.Concurrency)
	var wg sync.WaitGroup
	for i, job := range jobs {
		if ctx.Err() != nil {
			break
		}
		wg.Add(1)
		sem <- struct{}{}
		go func(i int, job episodeJob) {
			defer wg.Done()
			defer func() { <-sem }()
			prior := map[string]*store.ViewEpisode{}
			r := &results[i]
			for _, part := range job.parts {
				for _, g := range part {
					if _, ok := prior[g.session]; !ok {
						if e, err := m.Store.ViewEpisode(g.project, g.session); err == nil && e != nil {
							prior[g.session] = e
						}
					}
				}
				eps, us, calls, err := m.digestSplitting(job.project, part, prior, keys[job.project])
				r.calls += calls
				if err != nil {
					r.failed++
					m.Opt.Log("view: episode call for %d sessions skipped: %v", len(part), err)
					continue
				}
				for i := range eps {
					e := eps[i]
					prior[e.Session] = &e
				}
				r.updates = append(r.updates, us...)
			}
			// The last digest of each session is its episode.
			seen := map[string]bool{}
			for _, part := range job.parts {
				for _, g := range part {
					if seen[g.session] {
						continue
					}
					seen[g.session] = true
					if e, ok := prior[g.session]; ok && e.Digest != "" {
						r.eps = append(r.eps, *e)
					}
				}
			}
		}(i, job)
	}
	wg.Wait()
	var eps []store.ViewEpisode
	var updates []store.ViewUpdate
	calls, failed := 0, 0
	at := map[[2]string]int{}
	for _, r := range results {
		eps = append(eps, r.eps...)
		calls += r.calls
		failed += r.failed
		for _, u := range r.updates {
			k := [2]string{u.Project, u.Key}
			j, ok := at[k]
			if !ok {
				at[k] = len(updates)
				updates = append(updates, u)
				continue
			}
			updates[j].Exceptions = append(updates[j].Exceptions, u.Exceptions...)
			updates[j].Sources = append(updates[j].Sources, u.Sources...)
		}
	}
	return eps, updates, calls, failed
}

// digestSplitting runs digestCall, halving a packed call whose reply
// fails (most often cut off at the output limit) and retrying a single
// session once.
func (m *Maintainer) digestSplitting(project string, part []*sessionGroup, prior map[string]*store.ViewEpisode, keys []string) ([]store.ViewEpisode, []store.ViewUpdate, int, error) {
	eps, us, err := m.digestCall(project, part, prior, keys)
	if err == nil {
		return eps, us, 1, nil
	}
	if len(part) == 1 {
		g := part[0]
		if len(g.recs) < 2*minSplit {
			eps, us, err = m.digestCall(project, part, prior, keys)
			return eps, us, 2, err
		}
		// One session too dense for one reply: read it in two parts, the
		// second with the first's digest in view.
		m.Opt.Log("view: splitting a session of %d records: %v", len(g.recs), err)
		half := len(g.recs) / 2
		a, ua, ca, err := m.digestSplitting(project, []*sessionGroup{{project: g.project, session: g.session, recs: g.recs[:half]}}, prior, keys)
		if err != nil {
			return nil, nil, 1 + ca, err
		}
		local := map[string]*store.ViewEpisode{}
		for k, v := range prior {
			local[k] = v
		}
		for i := range a {
			local[a[i].Session] = &a[i]
		}
		b, ub, cb, err := m.digestSplitting(project, []*sessionGroup{{project: g.project, session: g.session, recs: g.recs[half:]}}, local, keys)
		if err != nil {
			return a, ua, 1 + ca + cb, nil
		}
		return b, append(ua, ub...), 1 + ca + cb, nil
	}
	m.Opt.Log("view: splitting an episode call of %d sessions: %v", len(part), err)
	half := len(part) / 2
	a, ua, ca, err := m.digestSplitting(project, part[:half], prior, keys)
	if err != nil {
		return nil, nil, 1 + ca, err
	}
	b, ub, cb, err := m.digestSplitting(project, part[half:], prior, keys)
	if err != nil {
		return a, ua, 1 + ca + cb, nil
	}
	return append(a, b...), append(ua, ub...), 1 + ca + cb, nil
}

// digestCall asks the model for the digests of one call's sessions.
// prior holds the earlier digest of sessions read before.
func (m *Maintainer) digestCall(project string, part []*sessionGroup, prior map[string]*store.ViewEpisode, keys []string) ([]store.ViewEpisode, []store.ViewUpdate, error) {
	var b strings.Builder
	var recs []batchRecord
	cont := false
	span := map[string][2]int{} // session -> its records' index range
	for _, g := range part {
		if fam := m.assigned[[2]string{project, g.session}]; fam != "" {
			fmt.Fprintf(&b, "\n=== SESSION %s (task family: %s) ===\n", g.session, fam)
		} else {
			fmt.Fprintf(&b, "\n=== SESSION %s ===\n", g.session)
		}
		if e := prior[g.session]; e != nil {
			cont = true
			fmt.Fprintf(&b, "EARLIER DIGEST (keys %s; outcome %q):\n%s\nNEW RECORDS:\n", strings.Join(e.Keys, ", "), e.Outcome, e.Digest)
		}
		start := len(recs)
		for _, r := range g.recs {
			b.WriteString(formatEpisodeRecord(len(recs), r))
			recs = append(recs, r)
		}
		span[g.session] = [2]int{start, len(recs)}
	}
	offered := m.shortlist(keys, b.String())
	list := "(none yet)"
	if len(offered) > 0 {
		list = strings.Join(offered, "\n")
	}
	note := ""
	if cont {
		note = earlierPartsNote
	}
	c, err := llm.CompleteOrGenerate(m.LLM, fmt.Sprintf(episodePrompt, note, list, b.String()))
	if err != nil {
		return nil, nil, err
	}
	if c.Truncated {
		return nil, nil, fmt.Errorf("view: episode reply cut off at the output limit")
	}
	reply, err := parseEpisodeReply(c.Text)
	if err != nil {
		return nil, nil, err
	}
	bySession := map[string]*sessionGroup{}
	for _, g := range part {
		bySession[g.session] = g
	}
	var eps []store.ViewEpisode
	var updates []store.ViewUpdate
	at := map[string]int{}
	update := func(key string) *store.ViewUpdate {
		j, ok := at[key]
		if !ok {
			at[key] = len(updates)
			j = len(updates)
			updates = append(updates, store.ViewUpdate{Project: project, Key: key})
		}
		return &updates[j]
	}
	for i, s := range reply.Sessions {
		g := bySession[strings.TrimSpace(s.Session)]
		if g == nil && i < len(part) && len(reply.Sessions) == len(part) {
			g = part[i] // a mangled id, but one reply per session in order
		}
		if g == nil || strings.TrimSpace(string(s.Digest)) == "" {
			continue
		}
		fam := m.assigned[[2]string{project, g.session}]
		var ks []string
		if fam != "" {
			ks = append(ks, fam)
		}
		for _, k := range s.Keys {
			if k = normalizeKey(k); k != "" && !contains(ks, k) && (fam == "" || !strings.HasPrefix(k, "task:")) {
				ks = append(ks, k)
			}
		}
		e := store.ViewEpisode{
			Project: project, Session: g.session, Outcome: normalizeOutcome(s.Outcome),
			Digest: strings.TrimSpace(string(s.Digest)), Keys: ks, Facts: len(g.recs),
			First: g.recs[0].fact.Timestamp, Last: g.recs[len(g.recs)-1].fact.Timestamp,
		}
		pick := func(idx []int) []types.FactID {
			var out []types.FactID
			sp := span[g.session]
			for _, i := range idx {
				if i >= sp[0] && i < sp[1] && !containsID(out, recs[i].fact.ID) {
					out = append(out, recs[i].fact.ID)
				}
			}
			return out
		}
		e.Evidence = store.EpisodeEvidence{Deliverable: pick(s.Evidence.Deliverable), Sources: pick(s.Evidence.Sources)}
		// How the session ended: its last records, whatever the call
		// pointed at. A later part's end replaces an earlier one's.
		for j := max(0, len(g.recs)-endRecords); j < len(g.recs); j++ {
			e.Evidence.End = append(e.Evidence.End, g.recs[j].fact.ID)
		}
		if p := prior[g.session]; p != nil {
			// A later part's deliverable supersedes an earlier one's;
			// sources accumulate.
			e.Evidence.Deliverable = mergeIDs(p.Evidence.Deliverable, e.Evidence.Deliverable)
			e.Evidence.Sources = mergeIDs(p.Evidence.Sources, e.Evidence.Sources)
			e.First = p.First
			e.Facts += p.Facts
			if len(ks) == 0 {
				e.Keys = p.Keys
			}
			if e.Outcome == "" {
				e.Outcome = p.Outcome
			}
		}
		if len(e.Keys) == 0 {
			e.Keys = []string{"task:general"}
		}
		eps = append(eps, e)
		ids := make([]types.FactID, len(g.recs))
		for j, r := range g.recs {
			ids[j] = r.fact.ID
		}
		for _, k := range e.Keys {
			u := update(k)
			u.Sources = append(u.Sources, ids...)
		}
		for _, x := range s.Exceptions {
			text := strings.TrimSpace(x.Text)
			if text == "" || x.Fact < 0 || x.Fact >= len(recs) {
				continue
			}
			f := recs[x.Fact].fact
			key := normalizeKey(x.Key)
			if key == "" || (fam != "" && strings.HasPrefix(key, "task:")) {
				key = e.Keys[0]
			}
			kind := strings.ToLower(strings.TrimSpace(x.Kind))
			if kind == "" {
				kind = "rule"
			}
			if last := &eps[len(eps)-1]; !contains(last.Keys, key) {
				// The session is part of the history of every row it
				// gave a rule to.
				last.Keys = append(last.Keys, key)
				update(key).Sources = append(update(key).Sources, ids...)
			}
			u := update(key)
			u.Exceptions = append(u.Exceptions, store.ViewException{
				FactID: f.ID, Kind: kind, Who: strings.TrimSpace(x.Who), Text: text,
				Verbatim: verbatimIn(text, f.Content), Timestamp: f.Timestamp,
			})
			u.Sources = append(u.Sources, f.ID)
		}
	}
	return eps, updates, nil
}

func formatEpisodeRecord(i int, r batchRecord) string {
	return fmt.Sprintf("[%d] (%s) %s; %s\n", i, types.Speaker(r.fact),
		r.fact.Timestamp.UTC().Format(time.RFC3339), clip(r.fact.Content, clipFor(r.fact)))
}

// rowHistory is the episodes of one row, oldest first.
type rowHistory struct {
	project, key string
	episodes     []store.ViewEpisode
	dreamed      int
	// related, on a task row about to be rewritten, are sessions of its
	// small project rows filed under other families (relatedEpisodes).
	related []store.ViewEpisode
}

func dreamStateName(project, key string) string {
	return dreamStatePrefix + project + "\x1f" + key
}

// histories returns each row's episodes and how many it had at its last
// rewrite.
func (m *Maintainer) histories() (map[[2]string]*rowHistory, error) {
	eps, err := m.Store.ViewEpisodes("")
	if err != nil {
		return nil, err
	}
	out := map[[2]string]*rowHistory{}
	for _, e := range eps {
		for _, k := range e.Keys {
			id := [2]string{e.Project, k}
			h := out[id]
			if h == nil {
				h = &rowHistory{project: e.Project, key: k}
				out[id] = h
			}
			h.episodes = append(h.episodes, e)
		}
	}
	for id, h := range out {
		if m.replayUntil > 0 && len(h.episodes) > 0 {
			var vis []store.ViewEpisode
			for _, e := range h.episodes {
				if m.replaySeen[e.Project+"\x1f"+e.Session] {
					vis = append(vis, e)
				}
			}
			h.episodes = vis
		}
		v, err := m.Store.ViewState(dreamStateName(id[0], id[1]))
		if err != nil {
			return nil, err
		}
		h.dreamed, _ = strconv.Atoi(v)
	}
	return out, nil
}

// due reports whether a row's history has grown enough since its last
// rewrite: by DreamGrowth of what it had then, and at least one episode.
// With all, any growth is enough.
func (m *Maintainer) due(h *rowHistory, all bool) bool {
	n := len(h.episodes)
	if n <= h.dreamed {
		return false
	}
	if all {
		return true
	}
	need := int(math.Ceil(m.Opt.DreamGrowth * float64(h.dreamed)))
	return n-h.dreamed >= max(1, need)
}

// dreamDue rewrites every row that is due, then the lesson layer of each
// project whose rows changed enough. It returns the rows rewritten.
func (m *Maintainer) dreamDue(ctx context.Context, all bool) (int, error) {
	hs, err := m.histories()
	if err != nil {
		return 0, err
	}
	var jobs []*rowHistory
	for _, h := range hs {
		if m.Opt.OnlyKeys != nil && !m.Opt.OnlyKeys[h.key] {
			continue
		}
		if m.due(h, all) {
			h.related = relatedEpisodes(h, hs)
			jobs = append(jobs, h)
		}
	}
	sort.Slice(jobs, func(i, j int) bool {
		if jobs[i].project != jobs[j].project {
			return jobs[i].project < jobs[j].project
		}
		return jobs[i].key < jobs[j].key
	})
	var (
		mu    sync.Mutex
		done  int
		first error
	)
	perProject := map[string]int{}
	sem := make(chan struct{}, m.Opt.Concurrency)
	var wg sync.WaitGroup
	for _, h := range jobs {
		if ctx.Err() != nil {
			break
		}
		wg.Add(1)
		sem <- struct{}{}
		go func(h *rowHistory) {
			defer wg.Done()
			defer func() { <-sem }()
			err := m.dreamRow(h)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				m.Opt.Log("view: dream %s: %v", h.key, err)
				if first == nil {
					first = err
				}
				return
			}
			done++
			perProject[h.project]++
		}(h)
	}
	wg.Wait()
	if len(jobs) > 0 {
		m.Opt.Log("view: rewrote %d of %d due rows", done, len(jobs))
	}
	if done == 0 && first != nil {
		return 0, first
	}
	for project, n := range perProject {
		if err := m.maybeLessons(project, n, all); err != nil {
			m.Opt.Log("view: lessons %s: %v", project, err)
		}
	}
	if all {
		// A flush also writes lessons a project never had.
		projects := map[string]bool{}
		for _, h := range hs {
			projects[h.project] = true
		}
		for p := range projects {
			if _, ok := perProject[p]; ok {
				continue
			}
			if has, _ := m.hasLessons(p); !has {
				if err := m.writeLessons(p); err != nil {
					m.Opt.Log("view: lessons %s: %v", p, err)
				}
			}
		}
	}
	return done, nil
}

func formatEpisode(e store.ViewEpisode) string {
	outcome := e.Outcome
	if outcome == "" {
		outcome = "outcome unknown"
	}
	return fmt.Sprintf("--- %s, session %s (%s)\n%s\n", e.First.UTC().Format("2006-01-02"), shortSession(e.Session), outcome, strings.TrimSpace(e.Digest))
}

// exceptionsBlock lists a row's verbatim exceptions, newest first, within
// maxChars, folding repeats into a count.
func exceptionsBlock(exs []store.ViewException, maxChars int) string {
	if len(exs) == 0 || maxChars <= 0 {
		return ""
	}
	type item struct {
		e     store.ViewException
		count int
	}
	var items []*item
	seen := map[string]*item{}
	for i := len(exs) - 1; i >= 0; i-- {
		e := exs[i]
		k := strings.ToLower(spaceRe.ReplaceAllString(strings.TrimSpace(e.Text), " "))
		if it, ok := seen[k]; ok {
			it.count++
			continue
		}
		it := &item{e: e, count: 1}
		seen[k] = it
		items = append(items, it)
	}
	var b strings.Builder
	b.WriteString("\nRULES STATED, VERBATIM (newest first):\n")
	for _, it := range items {
		who := ""
		if it.e.Who != "" {
			who = it.e.Who + "; "
		}
		times := ""
		if it.count > 1 {
			times = fmt.Sprintf("; stated %d times", it.count)
		}
		line := fmt.Sprintf("- %q (%s%s, %s%s)\n", oneLine(it.e.Text), who, it.e.Kind, it.e.Timestamp.UTC().Format("2006-01-02"), times)
		if b.Len()+len(line) > maxChars {
			fmt.Fprintf(&b, "- … %d more\n", len(items))
			break
		}
		b.WriteString(line)
	}
	return b.String()
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

// dreamRow rewrites one row from its history: in one call when the whole
// history fits in DreamChars, else by folding the episodes since the last
// rewrite into the current text, a budget's worth per call.
func (m *Maintainer) dreamRow(h *rowHistory) error {
	if err := m.Store.EnsureViewRow(h.project, h.key); err != nil {
		return err
	}
	row, err := m.row(h.project, h.key)
	if err != nil {
		return err
	}
	dl := m.dreamLLM()
	if !dl.CanGenerate() {
		return fmt.Errorf("view: the dream model cannot generate")
	}
	if m.replayUntil > 0 {
		var vis []store.ViewException
		for _, e := range row.Exceptions {
			if e.Timestamp.Unix() <= m.replayUntil {
				vis = append(vis, e)
			}
		}
		row.Exceptions = vis
	}
	budget := m.Opt.DreamChars
	exBudget := budget / 4
	var hist strings.Builder
	succ, fail := 0, 0
	for _, e := range h.episodes {
		hist.WriteString(formatEpisode(e))
		switch e.Outcome {
		case "success":
			succ++
		case "failure":
			fail++
		}
	}
	sections := fmt.Sprintf(rowSections, m.Opt.RowWords)
	pins, err := m.pinned(h.project, h.key)
	if err != nil {
		return err
	}
	pinBlock := pinnedBlock(pins)
	var text string
	related := relatedBlock(h.related)
	if hist.Len()+len(related)+min(exBudget, len(exceptionsBlock(row.Exceptions, exBudget))) <= budget {
		ex := pinBlock + related + exceptionsBlock(row.Exceptions, budget-hist.Len()-len(pinBlock)-len(related))
		if m.Opt.DrillChars > 0 && drillable(h) && fail > 0 && succ+fail >= 2 {
			// Digests paraphrase; when a task family has failures, the
			// rewrite also reads what selected sessions delivered and the
			// sources their outcome turned on, verbatim, related passes
			// included.
			if room := min(m.Opt.DrillChars, budget-hist.Len()-len(ex)); room >= 4*drillMinRecord {
				drill := h.episodes
				if rp := outcomeEpisodes(h.related, "success"); len(rp) > 0 {
					drill = append(append([]store.ViewEpisode{}, h.episodes...), rp...)
				}
				if raw := m.drillRecords(drill, room); raw != "" {
					ex += fmt.Sprintf(drillNote, raw)
					sections = strings.Replace(fmt.Sprintf(rowSections, 2*m.Opt.RowWords), rowFactsLine, rowFactsLine+drillSections, 1)
				}
			}
		}
		n := len(h.episodes)
		prompt := fmt.Sprintf(dreamPrompt, h.key, sections, n, succ, fail, n-succ-fail, hist.String(), ex)
		text, err = dl.Generate(prompt)
		if err != nil {
			return err
		}
		text = cleanSummary(text)
		// A draft that turns a split record into one method is rewritten
		// once, told which lines contradict which passing sessions.
		passes := append(outcomeEpisodes(h.episodes, "success"), outcomeEpisodes(h.related, "success")...)
		if bad := m.passConflicts(h.key, text, passes); len(bad) > 0 {
			m.Opt.Log("view: %s: draft contradicts passing sessions on %d lines; rewriting", h.key, len(bad))
			note := fmt.Sprintf(checkNote, strings.Join(bad, "\n"))
			again, err := dl.Generate(strings.Replace(prompt, "\nReply with the row only.", note+"\nReply with the row only.", 1))
			if err != nil {
				return err
			}
			text = cleanSummary(again)
		}
	} else {
		// Fold: current text plus the episodes since the last rewrite.
		text = row.Summary
		start := h.dreamed
		if text == "" {
			start = 0
		}
		if start > len(h.episodes) {
			start = 0
		}
		fresh := h.episodes[start:]
		cutoff := time.Time{}
		if len(fresh) > 0 {
			cutoff = fresh[0].First
		}
		var newEx []store.ViewException
		for _, e := range row.Exceptions {
			if !e.Timestamp.Before(cutoff) {
				newEx = append(newEx, e)
			}
		}
		for len(fresh) > 0 {
			cur := text
			if strings.TrimSpace(cur) == "" {
				cur = "(empty)"
			}
			room := budget - len(cur) - len(sections) - 1000
			ex := pinBlock + exceptionsBlock(newEx, min(exBudget, room/3))
			room -= len(ex)
			var chunk strings.Builder
			k := 0
			for k < len(fresh) {
				s := formatEpisode(fresh[k])
				if k > 0 && chunk.Len()+len(s) > room {
					break
				}
				chunk.WriteString(clip(s, max(room, 500)))
				k++
			}
			out, err := dl.Generate(fmt.Sprintf(foldPrompt, h.key, sections, cur, k, chunk.String(), ex))
			if err != nil {
				return err
			}
			text = cleanSummary(out)
			fresh = fresh[k:]
			newEx = nil
		}
	}
	text = m.pinRules(h, &pins, text)
	if err := m.setPinned(h.project, h.key, pins); err != nil {
		return err
	}
	if err := m.Store.SetViewSummary(h.project, h.key, text, nil, true); err != nil {
		return err
	}
	return m.Store.SetViewState(dreamStateName(h.project, h.key), strconv.Itoa(len(h.episodes)))
}

func (m *Maintainer) row(project, key string) (store.ViewRow, error) {
	rows, err := m.Store.ViewRows(project)
	if err != nil {
		return store.ViewRow{}, err
	}
	for _, r := range rows {
		if r.Key == key {
			return r, nil
		}
	}
	return store.ViewRow{Project: project, Key: key}, nil
}

func (m *Maintainer) hasLessons(project string) (bool, error) {
	r, err := m.row(project, lessonKey)
	return strings.TrimSpace(r.Summary) != "", err
}

// maybeLessons rewrites a project's lesson layer when the rows rewritten
// since its last rewrite reach a quarter of its rows (any, with all).
func (m *Maintainer) maybeLessons(project string, rewrote int, all bool) error {
	name := lessonState + "\x1f" + project
	v, err := m.Store.ViewState(name)
	if err != nil {
		return err
	}
	pending, _ := strconv.Atoi(v)
	pending += rewrote
	rows, err := m.Store.ViewRows(project)
	if err != nil {
		return err
	}
	written := 0
	for _, r := range rows {
		if !strings.HasPrefix(r.Key, "lesson:") && strings.TrimSpace(r.Summary) != "" {
			written++
		}
	}
	if pending == 0 || (!all && pending < max(5, written/4)) {
		return m.Store.SetViewState(name, strconv.Itoa(pending))
	}
	if err := m.writeLessons(project); err != nil {
		return err
	}
	return m.Store.SetViewState(name, "0")
}

// writeLessons writes a project's lesson:global row from its other rows,
// in one call when they fit in DreamChars, else from partial lesson sets
// over groups of rows, combined.
func (m *Maintainer) writeLessons(project string) error {
	if err := m.writeLessonRow(project, lessonKey, lessonPrompt, "Standing preferences; Universal lessons", m.Opt.LessonWords, true); err != nil {
		return err
	}
	if err := m.writeChecklist(project); err != nil {
		m.Opt.Log("view: checklist %s: %v", project, err)
	}
	return m.writeLessonRow(project, conductKey, conductPrompt, "Conduct hazards", m.Opt.LessonWords/2, false)
}

// writeLessonRow writes one lesson row from the project's other
// non-lesson rows with prompt (taking words and the rows), merging
// partial sets in sections. With pinned, every call is shown the rules
// the lesson layer must carry, and any the result leaves out is put back.
func (m *Maintainer) writeLessonRow(project, key, prompt, sections string, words int, pinned bool) error {
	rows, err := m.Store.ViewRows(project)
	if err != nil {
		return err
	}
	hs, err := m.histories()
	if err != nil {
		return err
	}
	var pins []*lessonPin
	if pinned {
		if pins, err = m.lessonPins(project, rows, hs); err != nil {
			return err
		}
		words += min(lessonPinWords*len(pins), lessonPinWordsMax)
	}
	pinBlock := lessonPinsBlock(pins)
	type entry struct {
		key, text string
		n         int
	}
	var entries []entry
	for _, r := range rows {
		if strings.HasPrefix(r.Key, "lesson:") || strings.TrimSpace(r.Summary) == "" {
			continue
		}
		n := 0
		if h := hs[[2]string{project, r.Key}]; h != nil {
			n = len(h.episodes)
		}
		entries = append(entries, entry{r.Key, strings.TrimSpace(r.Summary), n})
	}
	if len(entries) == 0 {
		return nil
	}
	sort.SliceStable(entries, func(i, j int) bool { return entries[i].n > entries[j].n })
	dl := m.dreamLLM()
	budget := max(m.Opt.DreamChars-4000-len(pinBlock), 2000)
	var groups []string
	var cur strings.Builder
	for _, e := range entries {
		s := fmt.Sprintf("### %s (%d sessions)\n%s\n\n", e.key, e.n, e.text)
		if cur.Len() > 0 && cur.Len()+len(s) > budget {
			groups = append(groups, cur.String())
			cur.Reset()
		}
		cur.WriteString(clip(s, budget))
	}
	if cur.Len() > 0 {
		groups = append(groups, cur.String())
	}
	// The persisted rules go only to the call that writes the final
	// text, so that no merge has to carry their tags through.
	prompts := make([]string, len(groups))
	for i, g := range groups {
		if len(groups) == 1 {
			g += pinBlock
		}
		prompts[i] = fmt.Sprintf(prompt, words, g)
	}
	partial, err := m.generateAll(dl, prompts)
	if err != nil {
		return err
	}
	for len(partial) > 1 {
		// Combine partial sets, as many per call as fit, all calls of a
		// round at once.
		var merges []string
		var b strings.Builder
		k := 0
		for i, p := range partial {
			s := fmt.Sprintf("--- set %d\n%s\n\n", i+1, p)
			if k >= 2 && b.Len()+len(s) > budget {
				merges = append(merges, fmt.Sprintf(lessonMergePrompt, sections, words, b.String()))
				b.Reset()
				k = 0
			}
			b.WriteString(s)
			k++
		}
		if k == 1 && len(merges) > 0 {
			// A lone set left over joins the last call.
			last := merges[len(merges)-1]
			merges[len(merges)-1] = strings.Replace(last, "\n\nReply with the combined lessons only.", "\n"+b.String()+"\nReply with the combined lessons only.", 1)
		} else {
			merges = append(merges, fmt.Sprintf(lessonMergePrompt, sections, words, b.String()))
		}
		if len(merges) == 1 && pinBlock != "" {
			merges[0] = strings.Replace(merges[0], "\n\nReply with the combined lessons only.", "\n"+pinBlock+"\nReply with the combined lessons only.", 1)
		}
		next, err := m.generateAll(dl, merges)
		if err != nil {
			return err
		}
		if len(next) >= len(partial) {
			partial = next[:1]
			break
		}
		partial = next
	}
	if err := m.Store.EnsureViewRow(project, key); err != nil {
		return err
	}
	text, back := partial[0], 0
	if pinned {
		text, back = enforceLessonPins(text, pins)
	}
	m.Opt.Log("view: wrote %s for %q from %d rows in %d groups, %d pinned rules (%d put back), %d words", key, project, len(entries), len(groups), len(pins), back, len(strings.Fields(text)))
	return m.Store.SetViewSummary(project, key, text, nil, true)
}

// consolidateKeys maps the keys a window's episodes created onto
// existing keys, or onto each other, when they name the same subject:
// episode calls run in parallel and each sees only the keys that existed
// when the window began, so two calls can coin synonyms. One cheap call
// per project with new keys; on failure the keys stay as proposed.
func (m *Maintainer) consolidateKeys(eps []store.ViewEpisode, updates []store.ViewUpdate, keys map[string][]string) ([]store.ViewEpisode, []store.ViewUpdate) {
	if !m.LLM.CanGenerate() {
		return eps, updates
	}
	type example struct{ key, text string }
	fresh := map[string][]example{}
	seen := map[[2]string]bool{}
	for _, e := range eps {
		for _, k := range e.Keys {
			if containsKey(keys[e.Project], k) || seen[[2]string{e.Project, k}] {
				continue
			}
			seen[[2]string{e.Project, k}] = true
			first, _, _ := strings.Cut(strings.TrimSpace(e.Digest), "\n")
			fresh[e.Project] = append(fresh[e.Project], example{k, clip(first, 300)})
		}
	}
	maps := map[string]map[string]string{}
	for project, ex := range fresh {
		var nb strings.Builder
		for _, x := range ex {
			fmt.Fprintf(&nb, "%s  (e.g. %s)\n", x.key, oneLine(x.text))
		}
		existing := sortedCopy(keys[project])
		list := "(none)"
		if len(existing) > 0 {
			list = strings.Join(existing, "\n")
		}
		c, err := llm.CompleteOrGenerate(m.LLM, fmt.Sprintf(keysPrompt, list, nb.String()))
		if err != nil || c.Truncated {
			m.Opt.Log("view: key consolidation skipped: %v", err)
			continue
		}
		var reply struct {
			Map map[string]string `json:"map"`
		}
		if err := json.Unmarshal([]byte(jsonObject(c.Text)), &reply); err != nil {
			m.Opt.Log("view: key consolidation skipped: %v", err)
			continue
		}
		mp := map[string]string{}
		for from, to := range reply.Map {
			from, to = normalizeKey(from), normalizeKey(to)
			if from == "" || to == "" || from == to || !seen[[2]string{project, from}] {
				continue
			}
			fk, _, _ := strings.Cut(from, ":")
			tk, _, _ := strings.Cut(to, ":")
			if fk != tk || (!containsKey(keys[project], to) && !seen[[2]string{project, to}]) {
				continue
			}
			mp[from] = to
		}
		// Resolve chains (a -> b -> c), ignoring cycles.
		for from := range mp {
			to := mp[from]
			for i := 0; i < 5; i++ {
				next, ok := mp[to]
				if !ok || next == from {
					break
				}
				to = next
			}
			if to != from {
				mp[from] = to
			} else {
				delete(mp, from)
			}
		}
		if len(mp) > 0 {
			m.Opt.Log("view: merged %d new keys into others", len(mp))
			maps[project] = mp
		}
	}
	if len(maps) == 0 {
		return eps, updates
	}
	for i := range eps {
		mp := maps[eps[i].Project]
		var ks []string
		for _, k := range eps[i].Keys {
			if to, ok := mp[k]; ok {
				k = to
			}
			if !contains(ks, k) {
				ks = append(ks, k)
			}
		}
		eps[i].Keys = ks
	}
	var out []store.ViewUpdate
	at := map[[2]string]int{}
	for _, u := range updates {
		if to, ok := maps[u.Project][u.Key]; ok {
			u.Key = to
		}
		k := [2]string{u.Project, u.Key}
		if j, ok := at[k]; ok {
			out[j].Exceptions = append(out[j].Exceptions, u.Exceptions...)
			out[j].Sources = append(out[j].Sources, u.Sources...)
			continue
		}
		at[k] = len(out)
		out = append(out, u)
	}
	return eps, out
}

// Redream rebuilds every row and the lesson layer from the episodes
// already in the view, without reading facts: it clears the rows' text,
// then replays the episodes in time order, step at a time, rewriting
// rows as their history grows, as UpdateV2 would have. Rows whose
// history ends up longer than DreamChars are folded. It lets one set of
// episodes be rewritten by different models and budgets.
func (m *Maintainer) Redream(ctx context.Context, step int) (int, error) {
	m.Opt = m.Opt.v2Defaults()
	if step <= 0 {
		step = 20
	}
	eps, err := m.Store.ViewEpisodes("")
	if err != nil {
		return 0, err
	}
	rows, err := m.Store.ViewRows("")
	if err != nil {
		return 0, err
	}
	projects := map[string]bool{}
	for _, r := range rows {
		projects[r.Project] = true
		if m.Opt.OnlyKeys != nil && !m.Opt.OnlyKeys[r.Key] {
			continue
		}
		if err := m.Store.SetViewSummary(r.Project, r.Key, "", nil, true); err != nil {
			return 0, err
		}
		if err := m.Store.SetViewState(dreamStateName(r.Project, r.Key), "0"); err != nil {
			return 0, err
		}
		if err := m.Store.SetViewState(pinnedStateName(r.Project, r.Key), ""); err != nil {
			return 0, err
		}
	}
	for p := range projects {
		if err := m.Store.SetViewState(lessonState+"\x1f"+p, "0"); err != nil {
			return 0, err
		}
		if err := m.Store.SetViewState(pinnedStateName(p, lessonKey), ""); err != nil {
			return 0, err
		}
	}
	m.replaySeen = map[string]bool{}
	defer func() { m.replaySeen, m.replayUntil = nil, 0 }()
	total := 0
	for i := 0; i < len(eps); {
		if err := ctx.Err(); err != nil {
			return total, err
		}
		end := min(i+step, len(eps))
		for _, e := range eps[i:end] {
			m.replaySeen[e.Project+"\x1f"+e.Session] = true
			if t := e.Last.Unix(); t > m.replayUntil {
				m.replayUntil = t
			}
		}
		i = end
		n, err := m.dreamDue(ctx, false)
		total += n
		if err != nil {
			return total, err
		}
		m.Opt.Log("view: replayed %d of %d episodes, %d rewrites", i, len(eps), total)
	}
	n, err := m.dreamDue(ctx, true)
	return total + n, err
}

// generateAll runs prompts on l, Concurrency at a time, and returns the
// cleaned replies in order.
func (m *Maintainer) generateAll(l llm.LLM, prompts []string) ([]string, error) {
	out := make([]string, len(prompts))
	errs := make([]error, len(prompts))
	sem := make(chan struct{}, m.Opt.Concurrency)
	var wg sync.WaitGroup
	for i, p := range prompts {
		wg.Add(1)
		sem <- struct{}{}
		go func(i int, p string) {
			defer wg.Done()
			defer func() { <-sem }()
			text, err := l.Generate(p)
			out[i], errs[i] = cleanSummary(text), err
		}(i, p)
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// drillRecords quotes, within maxChars, the evidence records of a row's
// most recent passing and failing sessions: the sources first, then the
// deliverable, each record clipped to its share of the budget.
func (m *Maintainer) drillRecords(eps []store.ViewEpisode, maxChars int) string {
	var passes, fails []store.ViewEpisode
	for i := len(eps) - 1; i >= 0; i-- {
		e := eps[i]
		if e.Evidence.Empty() {
			continue
		}
		switch {
		case e.Outcome == "success" && len(passes) < drillPasses:
			passes = append(passes, e)
		case e.Outcome == "failure" && len(fails) < drillFailures:
			fails = append(fails, e)
		}
	}
	picked := append(passes, fails...)
	if len(picked) == 0 {
		return ""
	}
	per := maxChars / len(picked)
	var b strings.Builder
	for _, e := range picked {
		var ids []types.FactID
		for _, id := range append(append(append([]types.FactID{}, e.Evidence.Sources...), e.Evidence.Deliverable...), e.Evidence.End...) {
			if !containsID(ids, id) {
				ids = append(ids, id)
			}
		}
		facts, err := m.Store.GetMany(ids)
		if err != nil || len(facts) == 0 {
			continue
		}
		role := map[types.FactID]string{}
		for _, id := range e.Evidence.End {
			role[id] = "end"
		}
		for _, id := range e.Evidence.Sources {
			role[id] = "source"
		}
		for _, id := range e.Evidence.Deliverable {
			role[id] = "deliverable"
		}
		// The session's own order, so its end comes last.
		sort.SliceStable(facts, func(i, j int) bool { return facts[i].Timestamp.Before(facts[j].Timestamp) })
		fmt.Fprintf(&b, "\n=== session %s (%s, %s)\n", shortSession(e.Session), e.Outcome, e.First.UTC().Format("2006-01-02"))
		clipAt := max(drillMinRecord, (per-100)/len(facts))
		for _, f := range facts {
			fmt.Fprintf(&b, "[%s] (%s) %s\n", role[f.ID], types.Speaker(f), clip(strings.TrimSpace(f.Content), clipAt))
		}
	}
	return b.String()
}

func containsID(ids []types.FactID, id types.FactID) bool {
	for _, x := range ids {
		if x == id {
			return true
		}
	}
	return false
}

// mergeIDs appends b's new ids to a, keeping the last evidenceCap.
func mergeIDs(a, b []types.FactID) []types.FactID {
	out := append([]types.FactID{}, a...)
	for _, id := range b {
		if !containsID(out, id) {
			out = append(out, id)
		}
	}
	if len(out) > evidenceCap {
		out = out[len(out)-evidenceCap:]
	}
	return out
}

// outcomeEpisodes returns the episodes of eps with the given outcome.
func outcomeEpisodes(eps []store.ViewEpisode, outcome string) []store.ViewEpisode {
	var out []store.ViewEpisode
	for _, e := range eps {
		if e.Outcome == outcome {
			out = append(out, e)
		}
	}
	return out
}
