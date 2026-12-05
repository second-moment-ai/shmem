package view

import (
	"regexp"
	"strings"

	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/types"
)

// The heuristic path maintains the view when the configured LLM cannot
// generate (the mock, keyword-only mode): every fact goes to its
// project's row, a user's sentence that reads as a rule or preference is
// kept verbatim as an exception, and summaries are keyword digests. It
// is coarse, but it needs no model and is deterministic.

var ruleRe = regexp.MustCompile(`(?i)^(use|avoid|prefer|keep|stop) |\b(i prefer|i'd prefer|i like|i want|please (always|never|use|don't|do not)|always|never|don't|do not|must|we decided|i decided|let's (use|go with|stick)|from now on|make sure)\b`)

var sentenceRe = regexp.MustCompile(`[^.!?\n]+[.!?]?`)

func heuristicRoute(l llm.LLM, b batch) []store.ViewUpdate {
	key := "project:" + projectName(b.project)
	u := store.ViewUpdate{Project: b.project, Key: key}
	var texts []string
	var ids []types.FactID
	var latest = b.records[0].fact.Timestamp
	for _, r := range b.records {
		f := r.fact
		ids = append(ids, f.ID)
		if f.Timestamp.After(latest) {
			latest = f.Timestamp
		}
		texts = append(texts, clip(f.Content, clipFor(f)))
		if types.Speaker(f) != types.SourceUser {
			continue
		}
		for _, s := range sentenceRe.FindAllString(f.Content, -1) {
			s = strings.TrimSpace(s)
			if len(s) < 8 || len(s) > 400 || !ruleRe.MatchString(s) {
				continue
			}
			u.Exceptions = append(u.Exceptions, store.ViewException{
				FactID: f.ID, Kind: "rule", Text: s, Verbatim: true, Timestamp: f.Timestamp,
			})
		}
	}
	if digest, err := l.GenerateSummary(texts); err == nil && digest != "" {
		u.Notes = []store.ViewNote{{Text: digest, FactIDs: ids, Timestamp: latest}}
	}
	u.Sources = ids
	return []store.ViewUpdate{u}
}

func heuristicSummary(l llm.LLM, summary string, notes []store.ViewNote) (string, error) {
	texts := []string{summary}
	for _, n := range notes {
		texts = append(texts, n.Text)
	}
	return l.GenerateSummary(texts)
}

func projectName(p string) string {
	if p == "" {
		return "default"
	}
	if k := normalizeKey("project:" + p); k != "" {
		return strings.TrimPrefix(k, "project:")
	}
	return "default"
}
