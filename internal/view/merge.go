package view

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/second-moment-ai/shmem/internal/store"
)

// mergeRows merges the pending notes of each row in rows whose pending
// notes reach minChars into its summary, Concurrency at a time.
func (m *Maintainer) mergeRows(ctx context.Context, rows map[[2]string]bool, minChars int) (int, error) {
	type job struct {
		project, key string
		notes        []store.ViewNote
	}
	var jobs []job
	for _, k := range sortedRowKeys(rows) {
		notes, err := m.Store.ViewNotes(k[0], k[1], true)
		if err != nil {
			return 0, err
		}
		chars := 0
		for _, n := range notes {
			chars += len(n.Text)
		}
		if len(notes) == 0 || chars < minChars {
			continue
		}
		jobs = append(jobs, job{k[0], k[1], notes})
	}
	var (
		mu     sync.Mutex
		merged int
		first  error
	)
	sem := make(chan struct{}, m.Opt.Concurrency)
	var wg sync.WaitGroup
	for _, j := range jobs {
		if ctx.Err() != nil {
			break
		}
		wg.Add(1)
		sem <- struct{}{}
		go func(j job) {
			defer wg.Done()
			defer func() { <-sem }()
			err := m.mergeRow(j.project, j.key, j.notes)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				m.Opt.Log("view: merge %s: %v", j.key, err)
				if first == nil {
					first = err
				}
				return
			}
			merged++
		}(j)
	}
	wg.Wait()
	if merged == 0 && first != nil {
		return 0, first
	}
	return merged, nil
}

func sortedRowKeys(rows map[[2]string]bool) [][2]string {
	out := make([][2]string, 0, len(rows))
	for k := range rows {
		out = append(out, k)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i][0] != out[j][0] {
			return out[i][0] < out[j][0]
		}
		return out[i][1] < out[j][1]
	})
	return out
}

// mergeChunkChars caps the notes in one merge or compaction call.
const mergeChunkChars = 60000

// mergeRow folds notes into the row's summary: summary' = merge(summary,
// notes), a chunk of notes per call.
func (m *Maintainer) mergeRow(project, key string, notes []store.ViewNote) error {
	summary, err := m.summary(project, key)
	if err != nil {
		return err
	}
	for _, chunk := range chunkNotes(notes, mergeChunkChars) {
		next, err := m.merge(key, summary, chunk)
		if err != nil {
			return err
		}
		summary = next
		ids := make([]int64, len(chunk))
		for i, n := range chunk {
			ids[i] = n.ID
		}
		if err := m.Store.SetViewSummary(project, key, summary, ids, false); err != nil {
			return err
		}
	}
	return nil
}

func (m *Maintainer) summary(project, key string) (string, error) {
	rows, err := m.Store.ViewRows(project)
	if err != nil {
		return "", err
	}
	for _, r := range rows {
		if r.Key == key {
			return r.Summary, nil
		}
	}
	return "", fmt.Errorf("view: no row %s", key)
}

func (m *Maintainer) merge(key, summary string, notes []store.ViewNote) (string, error) {
	if !m.LLM.CanGenerate() {
		return heuristicSummary(m.LLM, summary, notes)
	}
	cur := summary
	if strings.TrimSpace(cur) == "" {
		cur = "(empty)"
	}
	out, err := m.LLM.Generate(fmt.Sprintf(mergePrompt, key, summaryWords, cur, formatNotes(notes)))
	if err != nil {
		return "", err
	}
	return cleanSummary(out), nil
}

func formatNotes(notes []store.ViewNote) string {
	var b strings.Builder
	for _, n := range notes {
		fmt.Fprintf(&b, "- [%s] %s\n", n.Timestamp.UTC().Format("2006-01-02"), strings.ReplaceAll(strings.TrimSpace(n.Text), "\n", " "))
	}
	return b.String()
}

func chunkNotes(notes []store.ViewNote, maxChars int) [][]store.ViewNote {
	var out [][]store.ViewNote
	var cur []store.ViewNote
	size := 0
	for _, n := range notes {
		if len(cur) > 0 && size+len(n.Text) > maxChars {
			out = append(out, cur)
			cur, size = nil, 0
		}
		cur = append(cur, n)
		size += len(n.Text) + 16
	}
	if len(cur) > 0 {
		out = append(out, cur)
	}
	return out
}

// cleanSummary strips a think block and a code fence from a summary.
func cleanSummary(s string) string {
	if _, after, ok := strings.Cut(s, "</think>"); ok {
		s = after
	}
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, "```") {
		_, s, _ = strings.Cut(s, "\n")
		s = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(s), "```"))
	}
	return s
}

// Compact rebuilds the summary of each row selected by project, key and
// staleOnly from all the row's notes at once, oldest first, instead of
// the chain of incremental merges that produced it. Exceptions are not
// touched. project "" selects every project, key "" every row.
func (m *Maintainer) Compact(ctx context.Context, project, key string, staleOnly bool) (int, error) {
	rows, err := m.Store.ViewRows(project)
	if err != nil {
		return 0, err
	}
	var targets []store.ViewRow
	for _, r := range rows {
		if (key == "" || r.Key == key) && (!staleOnly || r.Stale) {
			targets = append(targets, r)
		}
	}
	var (
		mu    sync.Mutex
		done  int
		first error
	)
	sem := make(chan struct{}, m.Opt.Concurrency)
	var wg sync.WaitGroup
	for _, r := range targets {
		if ctx.Err() != nil {
			break
		}
		wg.Add(1)
		sem <- struct{}{}
		go func(r store.ViewRow) {
			defer wg.Done()
			defer func() { <-sem }()
			err := m.compactRow(r.Project, r.Key)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				m.Opt.Log("view: compact %s: %v", r.Key, err)
				if first == nil {
					first = err
				}
				return
			}
			done++
		}(r)
	}
	wg.Wait()
	return done, first
}

func (m *Maintainer) compactRow(project, key string) error {
	notes, err := m.Store.ViewNotes(project, key, false)
	if err != nil {
		return err
	}
	ids := make([]int64, len(notes))
	for i, n := range notes {
		ids[i] = n.ID
	}
	summary, err := m.reduce(key, notes)
	if err != nil {
		return err
	}
	return m.Store.SetViewSummary(project, key, summary, ids, true)
}

// reduce writes a summary from notes in one call when they fit, else
// summarizes each chunk and reduces the chunk summaries the same way.
func (m *Maintainer) reduce(key string, notes []store.ViewNote) (string, error) {
	if len(notes) == 0 {
		return "", nil
	}
	if !m.LLM.CanGenerate() {
		return heuristicSummary(m.LLM, "", notes)
	}
	chunks := chunkNotes(notes, mergeChunkChars)
	if len(chunks) == 1 {
		out, err := m.LLM.Generate(fmt.Sprintf(compactPrompt, key, summaryWords, formatNotes(notes)))
		if err != nil {
			return "", err
		}
		return cleanSummary(out), nil
	}
	var partial []store.ViewNote
	for _, c := range chunks {
		s, err := m.reduce(key, c)
		if err != nil {
			return "", err
		}
		partial = append(partial, store.ViewNote{Text: s, Timestamp: c[len(c)-1].Timestamp})
	}
	return m.reduce(key, partial)
}
