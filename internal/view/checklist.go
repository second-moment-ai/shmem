package view

import (
	"fmt"
	"sort"
	"strings"

	"github.com/second-moment-ai/shmem/internal/store"
)

// The lesson layer states standing preferences as prose, and agents
// read past the ones about what finished work must contain. So after
// lesson:global is written, one more call turns those rules into a short
// checklist, each item a concrete acceptance test drawn from the rules
// people stated verbatim, which an agent can verify against its own
// work before it ends. It is stored as the row's Deliverable checks
// section, and Read hands it back apart, to be shown first.

// checklistMax caps the checklist's items.
const checklistMax = 10

// checklistEvidenceChars bounds the verbatim rules the call reads.
const checklistEvidenceChars = 60000

const checklistPrompt = `Below are the standing preferences and lessons of a memory view, written from many past sessions, and the rules people stated in those sessions, verbatim. Write the view's deliverable checklist: the standing rules about what a finished deliverable must contain or satisfy, each as one item a future agent verifies against its own finished work before it ends.

- Take only rules the lessons state as standing preferences that apply across projects or tasks, about the content of the deliverable itself: what its code, documentation, examples, tests, changelog or output must include. Leave out the state it is left in (commits, branches, a clean tree, stray files, file paths), which the conduct hazards cover; rules for one organization, dataset or task; and rules about how to work, whom to ask or what to say.
- Include every such rule a person stated for all future work ("going forward", "by default") and every one inferred from a correction (a person had to ask for something the deliverable lacked), even if shown once; then the most often enforced.
- Each item gives the concrete acceptance test the verbatim rules support: what to look for in the finished files or output (which file or section, what it must contain, in what form) and how to check it (it runs as pasted; a command shows it). Not "test your changes" but, if the rules show it, "each new function has a test that fails without the change".
- When the verbatim rules ask for something particular for one kind of change (for async code, for CLI flags, for a breaking change), say so in the item.
- One rule per item; never merge two rules into one item. At most %d items of at most 35 words, one line each, starting "- ".

LESSONS:
%s
%s
Reply with the checklist lines only.`

// writeChecklist writes lesson:global's Deliverable checks from its
// text and the project's verbatim rules.
func (m *Maintainer) writeChecklist(project string) error {
	row, err := m.row(project, lessonKey)
	if err != nil || strings.TrimSpace(row.Summary) == "" {
		return err
	}
	_, lessons := splitChecklist(row.Summary)
	rows, err := m.Store.ViewRows(project)
	if err != nil {
		return err
	}
	var exs []store.ViewException
	for _, r := range rows {
		for _, e := range r.Exceptions {
			if m.replayUntil > 0 && e.Timestamp.Unix() > m.replayUntil {
				continue
			}
			exs = append(exs, e)
		}
	}
	// exceptionsBlock lists the newest first, from the end of its input.
	sort.SliceStable(exs, func(i, j int) bool { return exs[i].Timestamp.Before(exs[j].Timestamp) })
	out, err := m.dreamLLM().Generate(fmt.Sprintf(checklistPrompt, checklistMax, lessons, exceptionsBlock(exs, checklistEvidenceChars)))
	if err != nil {
		return err
	}
	var items []string
	for _, line := range strings.Split(cleanSummary(out), "\n") {
		t := strings.TrimSpace(line)
		if !strings.HasPrefix(t, "- ") && !strings.HasPrefix(t, "* ") && !strings.HasPrefix(t, "• ") {
			continue
		}
		if b := bullet(t); b != "" && len(items) < checklistMax {
			items = append(items, "- "+b)
		}
	}
	if len(items) == 0 {
		return nil
	}
	text := lessons + "\n\nDeliverable checks:\n" + strings.Join(items, "\n")
	m.Opt.Log("view: wrote %d deliverable checks for %q", len(items), project)
	return m.Store.SetViewSummary(project, lessonKey, text, nil, true)
}
