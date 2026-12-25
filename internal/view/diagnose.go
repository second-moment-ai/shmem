package view

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/second-moment-ai/shmem/internal/store"
)

// Diagnose revisits every drillable row whose history has both a failure
// and at least one other judged session, after the rows are written. One
// call per row reads the row, its episode digests and the raw records of
// selected passing and failing sessions, and rewrites the row with a
// Diagnosis section: the cause that best explains every judged outcome,
// committed to rather than left unresolved, and the working deliverable
// when a session passed. It also rewrites standing rules that send the
// agent back to the requester instead of delivering. The lesson layer of
// each project whose rows changed is rewritten after. It reads no facts
// beyond the rows' evidence, and returns the rows rewritten.
func (m *Maintainer) Diagnose(ctx context.Context) (int, error) {
	m.Opt = m.Opt.v2Defaults()
	dl := m.dreamLLM()
	if !dl.CanGenerate() {
		return 0, fmt.Errorf("view: the dream model cannot generate")
	}
	hs, err := m.histories()
	if err != nil {
		return 0, err
	}
	var jobs []*rowHistory
	for _, h := range hs {
		if m.Opt.OnlyKeys != nil && !m.Opt.OnlyKeys[h.key] {
			continue
		}
		succ, fail := outcomeCounts(h.episodes)
		if drillable(h) && fail > 0 && succ+fail >= 2 {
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
			changed, err := m.diagnoseRow(h)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				m.Opt.Log("view: diagnose %s: %v", h.key, err)
				if first == nil {
					first = err
				}
				return
			}
			if changed {
				done++
				perProject[h.project]++
			}
		}(h)
	}
	wg.Wait()
	m.Opt.Log("view: diagnosed %d of %d rows with judged failures", done, len(jobs))
	if done == 0 && first != nil {
		return 0, first
	}
	for project, n := range perProject {
		if err := m.maybeLessons(project, n, true); err != nil {
			m.Opt.Log("view: lessons %s: %v", project, err)
		}
	}
	return done, ctx.Err()
}

func outcomeCounts(eps []store.ViewEpisode) (succ, fail int) {
	for _, e := range eps {
		switch e.Outcome {
		case "success":
			succ++
		case "failure":
			fail++
		}
	}
	return succ, fail
}

// diagnoseRow rewrites one row with a Diagnosis section. It reports
// whether the row changed; a row with no text yet is left alone.
func (m *Maintainer) diagnoseRow(h *rowHistory) (bool, error) {
	row, err := m.row(h.project, h.key)
	if err != nil {
		return false, err
	}
	if strings.TrimSpace(row.Summary) == "" {
		return false, nil
	}
	budget := m.Opt.DreamChars
	drill := h.episodes
	if rp := outcomeEpisodes(h.related, "success"); len(rp) > 0 {
		drill = append(append([]store.ViewEpisode{}, h.episodes...), rp...)
	}
	raw := m.drillRecords(drill, min(max(m.Opt.DrillChars, 4*drillMinRecord), budget/2))
	room := budget - len(raw) - len(row.Summary) - 6000
	var hist strings.Builder
	for i, e := range h.episodes {
		s := formatEpisode(e)
		if hist.Len()+len(s) > room {
			fmt.Fprintf(&hist, "(… %d more sessions not shown)\n", len(h.episodes)-i)
			break
		}
		hist.WriteString(s)
	}
	succ, fail := outcomeCounts(h.episodes)
	n := len(h.episodes)
	prompt := fmt.Sprintf(diagnosePrompt, h.key, row.Summary, n, succ, fail, n-succ-fail, hist.String(), raw, 2*m.Opt.RowWords+300)
	text, err := m.dreamLLM().Generate(prompt)
	if err != nil {
		return false, err
	}
	text = cleanSummary(text)
	if strings.TrimSpace(text) == "" || !strings.Contains(text, "Diagnosis:") {
		return false, fmt.Errorf("reply has no Diagnosis section")
	}
	if err := m.Store.SetViewSummary(h.project, h.key, text, nil, true); err != nil {
		return false, err
	}
	return true, nil
}

// diagnosePrompt asks for a row rewritten with a committed diagnosis.
const diagnosePrompt = `You maintain one row of an agent's long-term memory: %q. The row below was written from the history of past sessions of this kind of task. Each session ended with the requester accepting or rejecting the work, judged by checks the agent never saw: hidden tests, a grader, or the requester's own expectations. The row lists what differed between passing and failing sessions but may leave the cause open. Your job is to work out the cause and rewrite the row so the next attempt passes.

CURRENT ROW:
%s

HISTORY: %d sessions (%d passed, %d failed, %d not judged), oldest first, as digests:
%s
RAW RECORDS of selected sessions, verbatim (clipped): what each delivered, the sources its outcome turned on, and how it ended.
%s

Diagnose before you write:
1. List every candidate cause: each difference between passing and failing deliverables, each way a deliverable departed from the request or its sources, and each input or condition a hidden check of this kind of task would plausibly exercise (empty or edge-case inputs, exact names and formats, files left behind, how the turn ended).
2. Test each candidate against every judged session: does it explain all the passes and all the failures? A cause that every failing session shares and no passing session has is strong; one that explains only some sessions is partial.
3. Commit to the cause, or the smallest set of causes, that best explains all the judged outcomes. If the evidence is not conclusive, still name the most likely one, say how likely, and name the runner-up. Never stop at "unresolved" when one candidate explains the record better than the others.

Then reply with the full row rewritten:
- Keep the row's sections and all its facts, names, paths, quotes and session ids, except where the diagnosis shows a line is wrong; then correct it.
- Add, right after Recognize, a section "Diagnosis:" with: the most likely cause, as a check the next attempt can run before finishing (for example "call it with an empty list; it must return a valid object, not raise"); how many judged sessions it explains, with ids; how sure it is, and the runner-up; and, when a session passed, the working deliverable from the raw records (code, payload, command or answer), quoted exactly or with only the changes the diagnosis requires, marked as such.
- These requesters judge only the work delivered. A reply that asks for missing information, waits for confirmation or hands the task back instead of delivering was rejected every time. Rewrite every standing rule that tells the agent to ask the requester, ask for a file, confirm first or hand back: say what to assume when the information is missing, deliver the work on that assumption, and state the assumption in the final reply. Keep rules that say what the work must contain.
- Lines short and plain, labels as in the row. No heading, no preamble. At most %d words.

Reply with the row only.`
