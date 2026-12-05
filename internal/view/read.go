package view

import (
	"fmt"
	"sort"
	"strings"

	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/store"
)

// ReadOptions tune Read. Zero values take the defaults.
type ReadOptions struct {
	// Project limits the read to one project's rows ("" reads all).
	Project string
	// Limit is how many rows to return. Default 5.
	Limit int
	// MaxExceptions caps the exceptions shown per row, most relevant
	// first. Default 25.
	MaxExceptions int
}

// Hit is a row relevant to a query, with its exceptions ordered most
// relevant first and cut to MaxExceptions (Omitted counts the rest).
type Hit struct {
	Row     store.ViewRow
	Score   float64
	Omitted int
}

// alwaysRelevant marks rows that apply to any task (the user's own
// preferences, global rules): they rank above rows with no match.
func alwaysRelevant(key string) bool {
	return key == "person:user" || key == "scope:global"
}

// Read returns the view rows most relevant to a query or task
// description. An empty query returns the most recently updated rows.
func Read(st *store.FactStore, query string, opt ReadOptions) ([]Hit, error) {
	if opt.Limit <= 0 {
		opt.Limit = 5
	}
	if opt.MaxExceptions <= 0 {
		opt.MaxExceptions = 25
	}
	ok, err := st.HasView()
	if err != nil || !ok {
		return nil, err
	}
	rows, err := st.ViewRows(opt.Project)
	if err != nil {
		return nil, err
	}
	var hits []Hit
	for _, r := range rows {
		h := Hit{Row: r}
		if strings.TrimSpace(query) == "" {
			h.Score = float64(r.UpdatedAt.Unix())
		} else {
			h.Score = rowScore(query, r)
			if h.Score <= 0 && !alwaysRelevant(r.Key) {
				continue
			}
		}
		hits = append(hits, h)
	}
	sort.SliceStable(hits, func(i, j int) bool { return hits[i].Score > hits[j].Score })
	if len(hits) > opt.Limit {
		hits = hits[:opt.Limit]
	}
	for i := range hits {
		ex := hits[i].Row.Exceptions
		scores := make([]float64, len(ex))
		for j, e := range ex {
			scores[j] = llm.ScoreRelevanceSimple(query, e.Who+" "+e.Text)
		}
		idx := make([]int, len(ex))
		for j := range idx {
			idx[j] = j
		}
		sort.SliceStable(idx, func(a, b int) bool {
			if scores[idx[a]] != scores[idx[b]] {
				return scores[idx[a]] > scores[idx[b]]
			}
			return ex[idx[a]].Timestamp.After(ex[idx[b]].Timestamp)
		})
		if len(idx) > opt.MaxExceptions {
			hits[i].Omitted = len(idx) - opt.MaxExceptions
			idx = idx[:opt.MaxExceptions]
		}
		picked := make([]store.ViewException, len(idx))
		for j, k := range idx {
			picked[j] = ex[k]
		}
		hits[i].Row.Exceptions = picked
	}
	return hits, nil
}

func rowScore(query string, r store.ViewRow) float64 {
	var b strings.Builder
	b.WriteString(r.Summary)
	for _, n := range r.Pending {
		b.WriteString("\n" + n.Text)
	}
	best := 0.0
	for _, e := range r.Exceptions {
		b.WriteString("\n" + e.Who + " " + e.Text)
		if s := llm.ScoreRelevanceSimple(query, e.Who+" "+e.Text); s > best {
			best = s
		}
	}
	score := 2*llm.ScoreRelevanceSimple(query, keyWords(r.Key)) + llm.ScoreRelevanceSimple(query, b.String()) + best
	if alwaysRelevant(r.Key) {
		score += 0.1
	}
	return score
}

// Format renders hits for an agent to read before it falls back to
// normal retrieval.
func Format(hits []Hit) string {
	if len(hits) == 0 {
		return "No view rows match.\n"
	}
	var b strings.Builder
	for i, h := range hits {
		if i > 0 {
			b.WriteString("\n")
		}
		r := h.Row
		fmt.Fprintf(&b, "## %s", r.Key)
		if r.Project != "" {
			fmt.Fprintf(&b, "  (project %s)", r.Project)
		}
		fmt.Fprintf(&b, "  [%d facts", r.Sources)
		if r.Stale {
			b.WriteString(", stale: a source was deleted")
		}
		b.WriteString("]\n")
		if s := strings.TrimSpace(r.Summary); s != "" {
			b.WriteString(s + "\n")
		}
		if len(r.Pending) > 0 {
			b.WriteString("Not yet merged:\n")
			for _, n := range r.Pending {
				fmt.Fprintf(&b, "- %s\n", strings.ReplaceAll(strings.TrimSpace(n.Text), "\n", " "))
			}
		}
		if len(r.Exceptions) > 0 {
			b.WriteString("Exceptions (verbatim; follow these over the summary):\n")
			for _, e := range r.Exceptions {
				mark := ""
				if !e.Verbatim {
					mark = ", paraphrased"
				}
				who := ""
				if e.Who != "" {
					who = e.Who + "; "
				}
				fmt.Fprintf(&b, "- %q (%s%s, %s%s, fact %s)\n", e.Text, who, e.Kind, e.Timestamp.UTC().Format("2006-01-02"), mark, e.FactID)
			}
			if h.Omitted > 0 {
				fmt.Fprintf(&b, "- … %d more exceptions on this row\n", h.Omitted)
			}
		}
	}
	return b.String()
}
