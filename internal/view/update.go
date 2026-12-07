package view

import (
	"context"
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

// cursorState is the view_state entry holding the arrival cursor: the
// facts rowid the view has read up to.
const cursorState = "cursor"

// Options tune a Maintainer. Zero values take the defaults.
type Options struct {
	// Settle holds back facts younger than this, so a session still in
	// progress is batched once rather than a few facts at a time.
	// Default 2 minutes; negative processes everything.
	Settle time.Duration
	// BatchChars caps the records in one routing call. Default 16,000.
	BatchChars int
	// WindowFacts is how many facts one window reads; the cursor moves
	// once per window, after everything in it is written. Default 1,000.
	WindowFacts int
	// MergeChars merges a row's pending notes into its summary once they
	// pass this many characters. Default 3,000.
	MergeChars int
	// Flush merges every row's pending notes at the end of Update.
	Flush bool
	// MaxFacts stops Update after about this many facts (0: no limit).
	MaxFacts int
	// Concurrency is how many model calls run at once. Default 4.
	Concurrency int
	// Embedder, when set, ranks existing keys by similarity to a batch
	// to choose the ones offered to the router.
	Embedder llm.Embedder
	// Now is the clock (tests).
	Now func() time.Time
	// Log receives progress lines.
	Log func(format string, args ...any)

	// The history-aware view (UpdateV2) only:

	// DreamLLM rewrites rows and the lesson layer (default: LLM).
	DreamLLM llm.LLM
	// EpisodeChars caps the records in one episode call. Default 60,000.
	EpisodeChars int
	// DreamChars caps the history one rewrite call sees; a row whose
	// history is longer is folded instead. Default 400,000.
	DreamChars int
	// DreamGrowth rewrites a row once its episodes have grown by this
	// fraction since its last rewrite. Default 0.5.
	DreamGrowth float64
	// RowWords and LessonWords cap a row's text and the lesson layer's.
	RowWords    int
	LessonWords int
	// DrillChars caps the raw records (the deliverables and decisive
	// sources of selected sessions) the rewrite of a task row, or of a
	// project or org row of up to 80 sessions, sees when its history has
	// failures. Default 80,000; negative turns drilling off.
	DrillChars int
	// Families assigns each new session's task: key against a persistent
	// registry of task families with descriptions, in one call per window
	// that sees the window's sessions side by side, rather than letting
	// each episode call coin a key and merging synonyms afterwards.
	Families bool
	// ReclusterGrowth rebuilds a project's family registry from all its
	// sessions at once when its sessions have grown by this fraction
	// since the last rebuild, and at the end of each UpdateV2 run that
	// added sessions. Default 1 (on doubling); negative turns it off.
	ReclusterGrowth float64
	// OnlyKeys, when set, limits Redream to these rows: the others keep
	// their text. The lesson layer is still written from every row.
	OnlyKeys map[string]bool
}

func (o Options) withDefaults() Options {
	if o.Settle == 0 {
		o.Settle = 2 * time.Minute
	}
	if o.BatchChars <= 0 {
		o.BatchChars = 16000
	}
	if o.WindowFacts <= 0 {
		o.WindowFacts = 1000
	}
	if o.MergeChars <= 0 {
		o.MergeChars = 3000
	}
	if o.Concurrency <= 0 {
		o.Concurrency = 4
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Log == nil {
		o.Log = func(string, ...any) {}
	}
	return o
}

// Stats counts what an Update or Compact did.
type Stats struct {
	Facts      int   // facts read past the cursor
	Batches    int   // routing calls (or heuristic batches)
	Failed     int   // batches whose routing failed and were skipped
	Exceptions int   // exceptions appended
	Notes      int   // notes appended
	Merges     int   // summary merges
	Rows       int   // rows touched
	Cursor     int64 // the cursor after the run
	Held       bool  // stopped at a fact younger than Settle
}

// Maintainer keeps the view in step with the store.
type Maintainer struct {
	Store *store.FactStore
	LLM   llm.LLM
	Opt   Options

	// Redream's replay: the episodes visible so far, and the newest
	// fact time among them (unix seconds; 0 when not replaying).
	replaySeen  map[string]bool
	replayUntil int64

	// assigned holds the task family of each session in the window being
	// digested (project, session), when Families is on.
	assigned map[[2]string]string
}

// NewMaintainer returns a maintainer over st using l, creating the view's
// tables if needed.
func NewMaintainer(st *store.FactStore, l llm.LLM, opt Options) (*Maintainer, error) {
	if err := st.EnsureView(); err != nil {
		return nil, err
	}
	return &Maintainer{Store: st, LLM: l, Opt: opt.withDefaults()}, nil
}

// Cursor returns the arrival cursor.
func (m *Maintainer) Cursor() (int64, error) {
	v, err := m.Store.ViewState(cursorState)
	if err != nil || v == "" {
		return 0, err
	}
	return strconv.ParseInt(v, 10, 64)
}

// batch is one routing call's worth of records, all from one project.
type batch struct {
	project string
	records []batchRecord
}

// Update reads the facts that arrived since the cursor and folds them
// into the view.
func (m *Maintainer) Update(ctx context.Context) (st Stats, err error) {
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
		batches := m.makeBatches(window)
		updates, failed := m.route(ctx, batches, keys)
		st.Batches += len(batches)
		st.Failed += failed
		for _, u := range updates {
			st.Exceptions += len(u.Exceptions)
			st.Notes += len(u.Notes)
			touched[[2]string{u.Project, u.Key}] = true
			if !containsKey(keys[u.Project], u.Key) {
				keys[u.Project] = append(keys[u.Project], u.Key)
			}
		}
		if err := m.Store.ApplyView(updates, map[string]string{cursorState: strconv.FormatInt(windowEnd, 10)}); err != nil {
			return st, err
		}
		cursor = windowEnd
		m.Opt.Log("view: read %d facts (cursor %d), %d batches, %d rows touched", st.Facts, cursor, st.Batches, len(touched))

		n, err := m.mergeRows(ctx, touched, m.Opt.MergeChars)
		st.Merges += n
		if err != nil {
			return st, err
		}
		if st.Held || len(facts) < m.Opt.WindowFacts || (m.Opt.MaxFacts > 0 && st.Facts >= m.Opt.MaxFacts) {
			break
		}
	}
	if m.Opt.Flush {
		n, err := m.mergeRows(ctx, touched, 1)
		st.Merges += n
		if err != nil {
			return st, err
		}
	}
	return st, nil
}

func containsKey(keys []string, k string) bool {
	for _, x := range keys {
		if x == k {
			return true
		}
	}
	return false
}

func (m *Maintainer) keysByProject() (map[string][]string, error) {
	rows, err := m.Store.ViewRows("")
	if err != nil {
		return nil, err
	}
	out := map[string][]string{}
	for _, r := range rows {
		out[r.Project] = append(out[r.Project], r.Key)
	}
	return out, nil
}

// makeBatches groups a window's facts by project and session, in order
// of first appearance, and packs the groups into routing calls of at
// most BatchChars. A session too big for one call is split.
func (m *Maintainer) makeBatches(facts []types.Fact) []batch {
	type group struct {
		project string
		recs    []batchRecord
	}
	var groups []*group
	index := map[[2]string]*group{}
	for _, f := range facts {
		if f.Metadata["kind"] == "share-event" || strings.TrimSpace(f.Content) == "" {
			continue
		}
		session := f.Metadata["session_id"]
		k := [2]string{f.Project, session}
		g, ok := index[k]
		if !ok {
			g = &group{project: f.Project}
			index[k] = g
			groups = append(groups, g)
		}
		g.recs = append(g.recs, batchRecord{fact: f, session: shortSession(session)})
	}
	var out []batch
	open := map[string]int{} // project -> index in out of its open batch
	size := map[int]int{}
	for _, g := range groups {
		for _, r := range g.recs {
			i, ok := open[g.project]
			c := recordChars(r)
			if !ok || size[i]+c > m.Opt.BatchChars {
				out = append(out, batch{project: g.project})
				i = len(out) - 1
				open[g.project] = i
			}
			out[i].records = append(out[i].records, r)
			size[i] += c
		}
	}
	return out
}

// shortSession keeps a session id readable in a prompt.
func shortSession(s string) string {
	if len(s) > 12 {
		return s[:12]
	}
	return s
}

// route runs the routing calls for a window's batches, Concurrency at a
// time, and returns the row updates, merged per row in batch order.
func (m *Maintainer) route(ctx context.Context, batches []batch, keys map[string][]string) ([]store.ViewUpdate, int) {
	results := make([][]store.ViewUpdate, len(batches))
	errs := make([]error, len(batches))
	sem := make(chan struct{}, m.Opt.Concurrency)
	var wg sync.WaitGroup
	for i, b := range batches {
		if ctx.Err() != nil {
			break
		}
		wg.Add(1)
		sem <- struct{}{}
		go func(i int, b batch) {
			defer wg.Done()
			defer func() { <-sem }()
			if !m.LLM.CanGenerate() {
				results[i] = heuristicRoute(m.LLM, b)
				return
			}
			results[i], errs[i] = m.routeSplitting(b, keys[b.project])
		}(i, b)
	}
	wg.Wait()
	failed := 0
	var out []store.ViewUpdate
	at := map[[2]string]int{}
	for i, us := range results {
		if errs[i] != nil {
			failed++
			m.Opt.Log("view: batch of %d records skipped: %v", len(batches[i].records), errs[i])
			continue
		}
		for _, u := range us {
			k := [2]string{u.Project, u.Key}
			j, ok := at[k]
			if !ok {
				at[k] = len(out)
				out = append(out, u)
				continue
			}
			out[j].Notes = append(out[j].Notes, u.Notes...)
			out[j].Exceptions = append(out[j].Exceptions, u.Exceptions...)
			out[j].Sources = append(out[j].Sources, u.Sources...)
		}
	}
	return out, failed
}

// maxOfferedKeys caps the existing keys listed in a routing prompt.
const maxOfferedKeys = 120

// minSplit is the smallest batch routeSplitting halves; below it a
// failed batch is retried once whole.
const minSplit = 4

// routeSplitting routes a batch, halving it when the reply fails (most
// often a reply cut off at the output limit by a batch dense with
// exceptions) and routing each half.
func (m *Maintainer) routeSplitting(b batch, keys []string) ([]store.ViewUpdate, error) {
	us, err := m.routeBatch(b, keys)
	if err == nil {
		return us, nil
	}
	if len(b.records) < minSplit {
		return m.routeBatch(b, keys)
	}
	m.Opt.Log("view: splitting a batch of %d records: %v", len(b.records), err)
	half := len(b.records) / 2
	a, err := m.routeSplitting(batch{project: b.project, records: b.records[:half]}, keys)
	if err != nil {
		return nil, err
	}
	c, err := m.routeSplitting(batch{project: b.project, records: b.records[half:]}, keys)
	if err != nil {
		return nil, err
	}
	return append(a, c...), nil
}

// routeBatch asks the model to route one batch.
func (m *Maintainer) routeBatch(b batch, keys []string) ([]store.ViewUpdate, error) {
	var recs strings.Builder
	for i, r := range b.records {
		recs.WriteString(formatRecord(i, r))
	}
	offered := m.shortlist(keys, recs.String())
	list := "(none yet)"
	if len(offered) > 0 {
		list = strings.Join(offered, "\n")
	}
	c, err := llm.CompleteOrGenerate(m.LLM, fmt.Sprintf(routePrompt, list, recs.String()))
	if err != nil {
		return nil, err
	}
	if c.Truncated {
		return nil, fmt.Errorf("view: routing reply cut off at the output limit")
	}
	reply, err := parseRouteReply(c.Text)
	if err != nil {
		return nil, err
	}
	return updatesFromReply(b, reply), nil
}

// updatesFromReply turns a routing reply into row updates, checking
// every exception against its record: one found there as written is
// verbatim; one that isn't keeps the model's text, marked so.
func updatesFromReply(b batch, reply routeReply) []store.ViewUpdate {
	var out []store.ViewUpdate
	at := map[string]int{}
	for _, row := range reply.Rows {
		key := normalizeKey(row.Key)
		if key == "" {
			continue
		}
		j, ok := at[key]
		if !ok {
			at[key] = len(out)
			j = len(out)
			out = append(out, store.ViewUpdate{Project: b.project, Key: key})
		}
		u := &out[j]
		var ids []types.FactID
		var latest time.Time
		seen := map[int]bool{}
		addFact := func(i int) {
			if i < 0 || i >= len(b.records) || seen[i] {
				return
			}
			seen[i] = true
			f := b.records[i].fact
			ids = append(ids, f.ID)
			if f.Timestamp.After(latest) {
				latest = f.Timestamp
			}
		}
		for _, i := range row.Facts {
			addFact(i)
		}
		for _, e := range row.Exceptions {
			text := strings.TrimSpace(e.Text)
			if text == "" || e.Fact < 0 || e.Fact >= len(b.records) {
				continue
			}
			addFact(e.Fact)
			f := b.records[e.Fact].fact
			kind := strings.ToLower(strings.TrimSpace(e.Kind))
			if kind == "" {
				kind = "rule"
			}
			u.Exceptions = append(u.Exceptions, store.ViewException{
				FactID: f.ID, Kind: kind, Who: strings.TrimSpace(e.Who), Text: text,
				Verbatim: verbatimIn(text, f.Content), Timestamp: f.Timestamp,
			})
		}
		if notes := strings.TrimSpace(row.Notes); notes != "" {
			u.Notes = append(u.Notes, store.ViewNote{Text: notes, FactIDs: ids, Timestamp: latest})
		}
		u.Sources = append(u.Sources, ids...)
	}
	return out
}

// shortlist picks the existing keys offered to the router: all of them
// when few, else the ones nearest the batch (by embedding when an
// embedder is set, else by keyword overlap), plus every project: and
// person: key, which most batches touch.
func (m *Maintainer) shortlist(keys []string, text string) []string {
	if len(keys) <= maxOfferedKeys {
		return sortedCopy(keys)
	}
	scores := make(map[string]float64, len(keys))
	if m.Opt.Embedder != nil {
		if s, err := embedScores(m.Opt.Embedder, keys, text); err == nil {
			scores = s
		}
	}
	if len(scores) == 0 {
		for _, k := range keys {
			scores[k] = llm.ScoreRelevanceSimple(keyWords(k), text)
		}
	}
	ranked := sortedCopy(keys)
	sort.SliceStable(ranked, func(i, j int) bool { return scores[ranked[i]] > scores[ranked[j]] })
	var out []string
	for _, k := range ranked {
		if len(out) < maxOfferedKeys || strings.HasPrefix(k, "project:") || strings.HasPrefix(k, "person:") {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

func sortedCopy(keys []string) []string {
	out := append([]string(nil), keys...)
	sort.Strings(out)
	return out
}

// keyWords is a key as words, for keyword scoring.
func keyWords(k string) string {
	return strings.NewReplacer(":", " ", "-", " ", "_", " ", "/", " ", ".", " ").Replace(k)
}

func embedScores(e llm.Embedder, keys []string, text string) (map[string]float64, error) {
	inputs := make([]string, 0, len(keys)+1)
	inputs = append(inputs, clip(text, 8000))
	for _, k := range keys {
		inputs = append(inputs, keyWords(k))
	}
	vecs, err := e.Embed(inputs)
	if err != nil || len(vecs) != len(inputs) {
		return nil, fmt.Errorf("embed keys: %v", err)
	}
	out := make(map[string]float64, len(keys))
	for i, k := range keys {
		out[k] = cosine(vecs[0], vecs[i+1])
	}
	return out, nil
}

func cosine(a, b []float32) float64 {
	var dot, na, nb float64
	for i := range a {
		if i >= len(b) {
			break
		}
		dot += float64(a[i]) * float64(b[i])
		na += float64(a[i]) * float64(a[i])
		nb += float64(b[i]) * float64(b[i])
	}
	if na == 0 || nb == 0 {
		return 0
	}
	return dot / (math.Sqrt(na) * math.Sqrt(nb))
}
