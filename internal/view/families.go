package view

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/second-moment-ai/shmem/internal/llm"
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
// A family, once registered, keeps its key and description.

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
		fmt.Fprintf(&ss, "%s: %s\n", g.session, opening(g))
	}
	c, err := llm.CompleteOrGenerate(m.LLM, fmt.Sprintf(familiesPrompt, reg.String(), ss.String()))
	if err != nil {
		return 0, err
	}
	if c.Truncated {
		return 0, fmt.Errorf("view: family reply cut off at the output limit")
	}
	var reply struct {
		New []struct {
			Key         string `json:"key"`
			Description string `json:"description"`
		} `json:"new"`
		Assign map[string]string `json:"assign"`
	}
	if err := json.Unmarshal([]byte(jsonObject(c.Text)), &reply); err != nil {
		return 0, fmt.Errorf("view: family reply: %w", err)
	}
	desc := map[string]string{}
	for _, n := range reply.New {
		if k := normalizeKey(n.Key); strings.HasPrefix(k, "task:") {
			desc[k] = oneLine(n.Description)
		}
	}
	added := 0
	for _, g := range chunk {
		k := normalizeKey(reply.Assign[g.session])
		if !strings.HasPrefix(k, "task:") {
			continue
		}
		if !known[k] {
			d := desc[k]
			if d == "" {
				d = clip(opening(g), 160)
			}
			*fs = append(*fs, family{Key: k, Description: d})
			known[k] = true
			added++
		}
		m.assigned[[2]string{project, g.session}] = k
	}
	return added, nil
}

func taskKeyOf(keys []string) string {
	for _, k := range keys {
		if strings.HasPrefix(k, "task:") {
			return k
		}
	}
	return ""
}
