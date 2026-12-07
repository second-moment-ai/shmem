package view

import (
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/store"
)

// A row's rewrite infers rules from the sessions routed to it. Two ways
// that goes wrong are handled here.
//
// A task row sees only the sessions assigned to its family, but a family
// assignment can miss: the passing sessions of one kind of request may
// have been filed under another family, leaving the task row only the
// failures, from which it infers the opposite of what passed. A small
// project row gathers the same line of work whatever family its
// sessions got, so a task row's rewrite is also shown the sessions with
// a known outcome on the small project rows most of its sessions share.
//
// And a rewrite can turn a split record into a single-method rule ("use
// only X", "ignore Y") although a session that passed used Y. After a
// rewrite of a row whose history has passing sessions, one check call on
// the episode model compares the rewrite's directive lines with those
// sessions; when a line contradicts one, the rewrite is run once more,
// told which lines and why.

// relatedMax caps the related sessions a task row's rewrite is shown.
const relatedMax = 8

// relatedEpisodes returns, for a task row, the sessions with a known
// outcome on the small project rows that at least half of its sessions
// share, which the row itself does not have: passes first, newest
// first, at most relatedMax, returned oldest first.
func relatedEpisodes(h *rowHistory, hs map[[2]string]*rowHistory) []store.ViewEpisode {
	if kind, _, _ := strings.Cut(h.key, ":"); kind != "task" || len(h.episodes) == 0 {
		return nil
	}
	own := map[string]bool{}
	count := map[string]int{}
	for _, e := range h.episodes {
		own[e.Session] = true
		for _, k := range e.Keys {
			if strings.HasPrefix(k, "project:") {
				count[k]++
			}
		}
	}
	var projects []string
	for k, n := range count {
		if 2*n >= len(h.episodes) {
			projects = append(projects, k)
		}
	}
	sort.Strings(projects)
	var cands []store.ViewEpisode
	seen := map[string]bool{}
	for _, k := range projects {
		p := hs[[2]string{h.project, k}]
		if p == nil || len(p.episodes) > drillMaxEpisodes {
			continue
		}
		for _, e := range p.episodes {
			if own[e.Session] || seen[e.Session] || e.Outcome == "" {
				continue
			}
			seen[e.Session] = true
			cands = append(cands, e)
		}
	}
	sort.SliceStable(cands, func(i, j int) bool {
		if (cands[i].Outcome == "success") != (cands[j].Outcome == "success") {
			return cands[i].Outcome == "success"
		}
		return cands[i].First.After(cands[j].First)
	})
	if len(cands) > relatedMax {
		cands = cands[:relatedMax]
	}
	sort.SliceStable(cands, func(i, j int) bool { return cands[i].First.Before(cands[j].First) })
	return cands
}

// relatedNote introduces the related sessions in a task row's rewrite.
const relatedNote = `
RELATED SESSIONS (%d): sessions on the same project as most of this row's sessions, filed under another task family, with their outcomes. Some may be this same kind of request, filed elsewhere: use one only when its request and sources match this row's, and then weigh it with the row's own sessions, by id, saying that it is related. A related session that passed with a method, source or value is a pass for that variant.
%s`

func relatedBlock(eps []store.ViewEpisode) string {
	if len(eps) == 0 {
		return ""
	}
	var b strings.Builder
	for _, e := range eps {
		b.WriteString(formatEpisode(e))
	}
	return fmt.Sprintf(relatedNote, len(eps), b.String())
}

// directiveRe matches a line that tells a future agent to use one thing
// alone or to leave something out.
var directiveRe = regexp.MustCompile(`(?i)\b(only|ignore|never|do not|don't|not the|instead of|rather than|avoid|skip|exclude|disregard|outranks?|overrides?|supersedes?)\b`)

// checkedSections are the row sections whose directives the check reads.
var checkedSections = []string{"standing rules", "what works", "procedure", "decisive differences"}

// checkPrompt asks whether a rewrite's directives contradict sessions
// that passed.
const checkPrompt = `Below are directive lines from a memory row that tells a future agent how to do one kind of work, and digests of past sessions of that work that PASSED. Find the lines that contradict a passing session: a line that tells the agent to use only one method, source, value or variant, or to ignore, avoid or exclude one, when a passing session used the other one, or the excluded one, and passed with it. A passing session that did a different kind of request does not count. A line that already names both variants, says which sessions passed with each, or says the choice is unresolved does not contradict. Do not flag a line for anything else.

LINES:
%s
PASSING SESSIONS:
%s
Reply with JSON only: {"conflicts":[{"line":3,"sessions":["<session id>"],"why":"<what the passing session did instead, in at most 25 words>"}]}; {"conflicts":[]} when none.`

// checkNote reruns a rewrite whose draft contradicted passing sessions.
const checkNote = `
CHECK OF A DRAFT: a draft of this rewrite stated the lines below, which contradict sessions that passed. When passing sessions used different methods, sources or variants, do not state "use only X" or "ignore Y": name each variant, which sessions passed and which failed with it and when, and what distinguishes them (date, requester, data source, wording of the request); if nothing in the history distinguishes them, say plainly that the choice is unresolved.
%s`

// passConflicts returns the directive lines of text that contradict one
// of passes, each with the sessions and the reason, as lines for
// checkNote; nil when there are none or the check cannot run.
func (m *Maintainer) passConflicts(key, text string, passes []store.ViewEpisode) []string {
	if len(passes) == 0 || m.LLM == nil || !m.LLM.CanGenerate() {
		return nil
	}
	var lines []string
	for _, label := range checkedSections {
		for _, item := range sectionItems(text, label) {
			if directiveRe.MatchString(item) {
				lines = append(lines, item)
			}
		}
	}
	if len(lines) == 0 {
		return nil
	}
	var lb, pb strings.Builder
	for i, l := range lines {
		fmt.Fprintf(&lb, "%d. %s\n", i+1, oneLine(l))
	}
	if len(passes) > relatedMax {
		passes = passes[len(passes)-relatedMax:]
	}
	for _, e := range passes {
		pb.WriteString(clip(formatEpisode(e), 2500))
	}
	c, err := llm.CompleteOrGenerate(m.LLM, fmt.Sprintf(checkPrompt, lb.String(), pb.String()))
	var reply struct {
		Conflicts []struct {
			Line     int      `json:"line"`
			Sessions []string `json:"sessions"`
			Why      string   `json:"why"`
		} `json:"conflicts"`
	}
	if err == nil && !c.Truncated {
		err = json.Unmarshal([]byte(jsonObject(c.Text)), &reply)
	}
	if err != nil {
		m.Opt.Log("view: pass check %s skipped: %v", key, err)
		return nil
	}
	known := map[string]bool{}
	for _, e := range passes {
		known[shortSession(e.Session)] = true
	}
	var out []string
	for _, cf := range reply.Conflicts {
		if cf.Line < 1 || cf.Line > len(lines) {
			continue
		}
		var ids []string
		for _, s := range cf.Sessions {
			if known[s] {
				ids = append(ids, s)
			}
		}
		if len(ids) == 0 {
			continue
		}
		out = append(out, fmt.Sprintf("- %q contradicts passing session %s: %s", oneLine(lines[cf.Line-1]), strings.Join(ids, ", "), oneLine(cf.Why)))
	}
	return out
}

// precedenceRe matches a rule that resolves a conflict between sources.
var precedenceRe = regexp.MustCompile(`(?i)\b(outranks?|supersedes?|takes? precedence|overrides?|wins over|prevails? over|trumps?)\b`)

// pinEligible reports whether a standing rule a rewrite wrote may be
// pinned: one it inferred from corrections, or one that says which of
// two conflicting sources wins, so that neither washes out of a later
// rewrite silently.
func pinEligible(plain string) bool {
	return inferredRe.MatchString(plain) || precedenceRe.MatchString(plain)
}
