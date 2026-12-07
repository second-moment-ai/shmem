package view

import (
	"context"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"math"
	"sort"
	"strconv"
	"strings"

	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/types"
)

// Task families are the history-aware view's most important keys: a
// task: row gathers the sessions of one kind of work, and its rewrite
// compares their outcomes. Left to the episode calls, the key a session
// gets depends on which other sessions shared its call and on the order
// sessions arrived in, and synonym merging afterwards only partly repairs
// that. With Families on, a project keeps a registry of task families,
// each with a description, and each window's new sessions are assigned
// to it side by side, in calls that see their opening records together.
// Between re-clusterings, a family, once registered, keeps its key and
// description.
//
// Assigning window by window still depends on arrival order: the first
// window's sessions set how fine the families are. So as a project's
// sessions grow (by ReclusterGrowth, and at the end of a run) the
// registry is rebuilt from all its sessions' openings at once, in an
// order fixed by the session ids rather than by arrival, and sessions
// whose family changed move rows.

// openingStatePrefix names the view_state entry holding a session's
// opening, kept for re-clustering.
const openingStatePrefix = "opening\x1f"

// reclusterStatePrefix names the view_state entry holding how many
// sessions a project had at its last re-clustering.
const reclusterStatePrefix = "recluster\x1f"

// reclusterMin is the fewest sessions worth re-clustering.
const reclusterMin = 20

// defaultReclusterGrowth re-clusters when sessions double;
// finalReclusterGrowth, at the end of a run, when they grew by a tenth.
const (
	defaultReclusterGrowth = 1.0
	finalReclusterGrowth   = 0.1
)

// familiesState names the view_state entry holding a project's registry.
const familiesState = "families\x1f"

// familiesPerCall caps the sessions assigned in one call; a window's
// calls run one after another so each sees the families the last added.
const familiesPerCall = 60

// openingChars is how much of a session's opening request an assignment
// call sees: the start and the end of its first user record.
const openingChars = 700

// family is one registry entry.
type family struct {
	Key         string `json:"key"`
	Description string `json:"description"`
}

func (m *Maintainer) families(project string) ([]family, error) {
	v, err := m.Store.ViewState(familiesState + project)
	if err != nil || v == "" {
		return nil, err
	}
	var fs []family
	if err := json.Unmarshal([]byte(v), &fs); err != nil {
		return nil, fmt.Errorf("view: families of %q: %w", project, err)
	}
	return fs, nil
}

func (m *Maintainer) setFamilies(project string, fs []family) error {
	b, err := json.Marshal(fs)
	if err != nil {
		return err
	}
	return m.Store.SetViewState(familiesState+project, string(b))
}

// opening is the start of a session as an assignment call sees it: its
// first two user records (head and tail of each, since a request often
// follows a long policy or an environment preamble), else its first
// record.
func opening(g *sessionGroup) string {
	var parts []string
	for i := range g.recs {
		if types.Speaker(g.recs[i].fact) != types.SourceUser {
			continue
		}
		parts = append(parts, headTail(oneLine(g.recs[i].fact.Content), openingChars))
		if len(parts) == 2 {
			break
		}
	}
	if len(parts) == 0 {
		parts = append(parts, headTail(oneLine(g.recs[0].fact.Content), openingChars))
	}
	return strings.Join(parts, " | ")
}

// headTail keeps the first and last n/2 bytes of s.
func headTail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	half := n / 2
	head, tail := clip(s, half), s[len(s)-half:]
	for len(tail) > 0 && (tail[0]&0xC0) == 0x80 {
		tail = tail[1:]
	}
	return head + " … " + tail
}

// assignFamilies sets m.assigned for a window's sessions: a session read
// before keeps its task key; the others are assigned against each
// project's registry, which grows by the families the calls create. The
// registry's keys join the project's existing keys. It returns the calls
// made; a failed call leaves its sessions to the episode call.
func (m *Maintainer) assignFamilies(groups []*sessionGroup, keys map[string][]string) int {
	m.assigned = map[[2]string]string{}
	if !m.Opt.Families || !m.LLM.CanGenerate() {
		return 0
	}
	var projects []string
	pending := map[string][]*sessionGroup{}
	for _, g := range groups {
		if strings.HasPrefix(g.session, "notes-") || len(g.recs) == 0 {
			continue
		}
		if e, err := m.Store.ViewEpisode(g.project, g.session); err == nil && e != nil {
			if k := taskKeyOf(e.Keys); k != "" {
				m.assigned[[2]string{g.project, g.session}] = k
				continue
			}
		}
		if _, ok := pending[g.project]; !ok {
			projects = append(projects, g.project)
		}
		pending[g.project] = append(pending[g.project], g)
		if err := m.Store.SetViewState(openingStateName(g.project, g.session), opening(g)); err != nil {
			m.Opt.Log("view: saving an opening: %v", err)
		}
	}
	calls := 0
	for _, project := range projects {
		fs, err := m.families(project)
		if err != nil {
			m.Opt.Log("view: %v", err)
			continue
		}
		gs := pending[project]
		for i := 0; i < len(gs); i += familiesPerCall {
			chunk := gs[i:min(i+familiesPerCall, len(gs))]
			calls++
			added, err := m.assignChunk(project, chunk, &fs)
			if err != nil {
				m.Opt.Log("view: family assignment for %d sessions skipped: %v", len(chunk), err)
				continue
			}
			if added > 0 {
				m.Opt.Log("view: %d new task families (%d registered)", added, len(fs))
			}
		}
		if err := m.setFamilies(project, fs); err != nil {
			m.Opt.Log("view: saving families: %v", err)
		}
		for _, f := range fs {
			if !containsKey(keys[project], f.Key) {
				keys[project] = append(keys[project], f.Key)
			}
		}
	}
	return calls
}

// assignChunk runs one assignment call and records its result in
// m.assigned and *fs. It returns how many families it registered.
func (m *Maintainer) assignChunk(project string, chunk []*sessionGroup, fs *[]family) (int, error) {
	items := make([]familyItem, len(chunk))
	for i, g := range chunk {
		items[i] = familyItem{g.session, opening(g)}
	}
	assign, added, err := m.assignItems(items, fs)
	if err != nil {
		return 0, err
	}
	for s, k := range assign {
		m.assigned[[2]string{project, s}] = k
	}
	return added, nil
}

// familyItem is a session as an assignment call sees it.
type familyItem struct{ session, opening string }

// assignItems runs one assignment call over items against *fs, which
// grows by the families the call creates. It returns each session's
// family and how many it registered.
func (m *Maintainer) assignItems(chunk []familyItem, fs *[]family) (map[string]string, int, error) {
	var reg strings.Builder
	known := map[string]bool{}
	for _, f := range *fs {
		known[f.Key] = true
		fmt.Fprintf(&reg, "%s: %s\n", f.Key, f.Description)
	}
	if reg.Len() == 0 {
		reg.WriteString("(none yet)\n")
	}
	var ss strings.Builder
	for _, g := range chunk {
		fmt.Fprintf(&ss, "%s: %s\n", g.session, g.opening)
	}
	c, err := llm.CompleteOrGenerate(m.LLM, fmt.Sprintf(familiesPrompt, reg.String(), ss.String()))
	if err != nil {
		return nil, 0, err
	}
	if c.Truncated {
		return nil, 0, fmt.Errorf("view: family reply cut off at the output limit")
	}
	var reply struct {
		New []struct {
			Key         string `json:"key"`
			Description string `json:"description"`
		} `json:"new"`
		Assign map[string]string `json:"assign"`
	}
	if err := json.Unmarshal([]byte(jsonObject(c.Text)), &reply); err != nil {
		return nil, 0, fmt.Errorf("view: family reply: %w", err)
	}
	desc := map[string]string{}
	for _, n := range reply.New {
		if k := normalizeKey(n.Key); strings.HasPrefix(k, "task:") {
			desc[k] = oneLine(n.Description)
		}
	}
	added := 0
	out := map[string]string{}
	for _, g := range chunk {
		k := normalizeKey(reply.Assign[g.session])
		if !strings.HasPrefix(k, "task:") {
			continue
		}
		if !known[k] {
			d := desc[k]
			if d == "" {
				d = clip(g.opening, 160)
			}
			*fs = append(*fs, family{Key: k, Description: d})
			known[k] = true
			added++
		}
		out[g.session] = k
	}
	return out, added, nil
}

func openingStateName(project, session string) string {
	return openingStatePrefix + project + "\x1f" + session
}

// canonical orders sessions by a hash of their id: a fixed order that
// does not depend on when they arrived.
func canonical(items []familyItem) {
	h := func(s string) uint64 {
		f := fnv.New64a()
		f.Write([]byte(s)) //nolint:errcheck
		return f.Sum64()
	}
	sort.Slice(items, func(i, j int) bool { return h(items[i].session) < h(items[j].session) })
}

// recluster rebuilds each project's family registry from all its
// sessions' openings when its sessions have grown by ReclusterGrowth
// since the last time (with final, by a tenth), and moves the sessions
// whose family changed. It returns the calls made.
func (m *Maintainer) recluster(ctx context.Context, final bool) (int, error) {
	if !m.Opt.Families || !m.LLM.CanGenerate() || m.Opt.ReclusterGrowth < 0 {
		return 0, nil
	}
	base := m.Opt.ReclusterGrowth
	if base == 0 {
		base = defaultReclusterGrowth
	}
	eps, err := m.Store.ViewEpisodes("")
	if err != nil {
		return 0, err
	}
	byProject := map[string][]store.ViewEpisode{}
	var projects []string
	for _, e := range eps {
		if strings.HasPrefix(e.Session, "notes-") || taskKeyOf(e.Keys) == "" {
			continue
		}
		if _, ok := byProject[e.Project]; !ok {
			projects = append(projects, e.Project)
		}
		byProject[e.Project] = append(byProject[e.Project], e)
	}
	calls := 0
	for _, project := range projects {
		if err := ctx.Err(); err != nil {
			return calls, err
		}
		pe := byProject[project]
		v, err := m.Store.ViewState(reclusterStatePrefix + project)
		if err != nil {
			return calls, err
		}
		last, _ := strconv.Atoi(v)
		n := len(pe)
		// Mid-run, on growth; at the end of a run, on a tenth more, so a
		// run that adds a session or two doesn't redo every assignment.
		growth := base
		if final {
			growth = math.Min(growth, finalReclusterGrowth)
		}
		if n < reclusterMin || n <= last || float64(n) < math.Ceil((1+growth)*float64(last)) {
			continue
		}
		c, err := m.reclusterProject(project, pe)
		calls += c
		if err != nil {
			m.Opt.Log("view: re-clustering %q skipped: %v", project, err)
			continue
		}
		if err := m.Store.SetViewState(reclusterStatePrefix+project, strconv.Itoa(n)); err != nil {
			return calls, err
		}
	}
	return calls, nil
}

// reclusterProject assigns all of a project's sessions afresh, in two
// passes in canonical order: the first builds a registry from nothing,
// the second assigns every session against the whole of it, so the
// sessions seen first are judged like the rest. A new family that
// gathers mostly the sessions of an old one takes the old key, so rows
// keep their names where the grouping held.
func (m *Maintainer) reclusterProject(project string, eps []store.ViewEpisode) (int, error) {
	items := make([]familyItem, 0, len(eps))
	old := map[string]string{}
	for _, e := range eps {
		op, err := m.Store.ViewState(openingStateName(project, e.Session))
		if err != nil {
			return 0, err
		}
		if op == "" {
			first, _, _ := strings.Cut(strings.TrimSpace(e.Digest), "\n")
			op = clip(oneLine(first), openingChars)
		}
		items = append(items, familyItem{e.Session, op})
		old[e.Session] = taskKeyOf(e.Keys)
	}
	canonical(items)
	var fs []family
	calls := 0
	assign := map[string]string{}
	for pass := 0; pass < 2; pass++ {
		for i := 0; i < len(items); i += familiesPerCall {
			chunk := items[i:min(i+familiesPerCall, len(items))]
			calls++
			a, _, err := m.assignItems(chunk, &fs)
			if err != nil {
				m.Opt.Log("view: re-clustering call for %d sessions failed: %v", len(chunk), err)
				continue
			}
			for s, k := range a {
				assign[s] = k
			}
		}
	}
	// Keep the families some session ended in, under the old key that
	// most of their sessions had, when most did and no other family
	// claims it.
	members := map[string][]string{}
	for s, k := range assign {
		members[k] = append(members[k], s)
	}
	rename := map[string]string{}
	taken := map[string]bool{}
	var keys []string
	for k := range members {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return len(members[keys[i]]) > len(members[keys[j]]) })
	for _, k := range keys {
		count := map[string]int{}
		for _, s := range members[k] {
			count[old[s]]++
		}
		best, bn := "", 0
		for ok, c := range count {
			if c > bn || (c == bn && ok < best) {
				best, bn = ok, c
			}
		}
		to := k
		if best != "" && 2*bn > len(members[k]) && !taken[best] {
			to = best
		}
		for taken[to] {
			to += "-2"
		}
		taken[to] = true
		rename[k] = to
	}
	var reg []family
	for _, f := range fs {
		if to, ok := rename[f.Key]; ok {
			reg = append(reg, family{Key: to, Description: f.Description})
		}
	}
	var moves []store.ViewKeyMove
	for _, it := range items {
		k, ok := assign[it.session]
		if !ok {
			continue // its calls failed: it keeps its family
		}
		if to := rename[k]; to != old[it.session] {
			moves = append(moves, store.ViewKeyMove{Session: it.session, From: old[it.session], To: to})
		}
	}
	changed, err := m.Store.MoveViewSessions(project, moves, func(key string) string { return dreamStateName(project, key) })
	if err != nil {
		return calls, err
	}
	for _, key := range changed {
		// A row whose history changed is rewritten.
		if err := m.Store.SetViewState(dreamStateName(project, key), "0"); err != nil {
			return calls, err
		}
	}
	if err := m.setFamilies(project, reg); err != nil {
		return calls, err
	}
	m.Opt.Log("view: re-clustered %d sessions of %q into %d families; %d moved", len(items), project, len(reg), len(moves))
	return calls, nil
}

func taskKeyOf(keys []string) string {
	for _, k := range keys {
		if strings.HasPrefix(k, "task:") {
			return k
		}
	}
	return ""
}
