package view

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/types"
)

// dreamer answers episode, rewrite, fold and lesson prompts, recording
// what it was asked.
type dreamer struct {
	llm.MockLLM
	mu      sync.Mutex
	prompts map[string][]string
}

func (d *dreamer) CanGenerate() bool { return true }

var sessionHeadRe = regexp.MustCompile(`=== SESSION (\S+) ===`)

func (d *dreamer) Generate(prompt string) (string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.prompts == nil {
		d.prompts = map[string][]string{}
	}
	switch {
	case strings.Contains(prompt, "SESSIONS (records"):
		d.prompts["episode"] = append(d.prompts["episode"], prompt)
		var parts []string
		for _, m := range sessionHeadRe.FindAllStringSubmatch(prompt, -1) {
			outcome := "success"
			if m[1] == "s2" {
				outcome = "failure"
			}
			ex := ""
			if m[1] == "s1" {
				ex = `{"fact":0,"key":"scope:git","kind":"preference","who":"","text":"never squash commits when merging"}`
			}
			parts = append(parts, `{"session":"`+m[1]+`","outcome":"`+outcome+`","keys":["task:webapp-maintenance","project:webapp"],"digest":"digest of `+m[1]+`","exceptions":[`+ex+`]}`)
		}
		return `{"sessions":[` + strings.Join(parts, ",") + `]}`, nil
	case strings.Contains(prompt, "CURRENT ROW:"):
		d.prompts["fold"] = append(d.prompts["fold"], prompt)
		return "folded row", nil
	case strings.Contains(prompt, "HISTORY ("):
		d.prompts["dream"] = append(d.prompts["dream"], prompt)
		return "Recognize: webapp work\nWhat fails: s2", nil
	case strings.Contains(prompt, "cross-cutting lessons"):
		d.prompts["lesson"] = append(d.prompts["lesson"], prompt)
		return "Standing preferences: user: no squash", nil
	}
	d.prompts["other"] = append(d.prompts["other"], prompt)
	return "", nil
}

func TestUpdateV2EpisodesDreamsLessons(t *testing.T) {
	st := openStore(t)
	seed(t, st)
	d := &dreamer{}
	m, err := NewMaintainer(st, d, Options{Settle: -1, Flush: true})
	if err != nil {
		t.Fatal(err)
	}
	stats, err := m.UpdateV2(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if stats.Facts != 4 || stats.Notes != 2 {
		t.Fatalf("stats = %+v", stats)
	}
	eps, err := st.ViewEpisodes("")
	if err != nil || len(eps) != 2 {
		t.Fatalf("episodes = %v, %v", eps, err)
	}
	if eps[0].Session != "s1" || eps[0].Outcome != "success" || eps[1].Outcome != "failure" {
		t.Fatalf("episodes = %+v", eps)
	}
	if len(d.prompts["episode"]) != 1 {
		t.Fatalf("episode calls = %d, want both sessions packed in one", len(d.prompts["episode"]))
	}
	// Both rows were rewritten from the full history, which carries both
	// sessions and their outcomes.
	dreams := d.prompts["dream"]
	if len(dreams) < 2 {
		t.Fatalf("dream calls = %d", len(dreams))
	}
	var last string
	for _, p := range dreams {
		if strings.Contains(p, "keyed task:webapp-maintenance") {
			last = p
		}
	}
	if !strings.Contains(last, "digest of s1") || !strings.Contains(last, "(failure)") {
		t.Fatalf("dream prompt lacks history:\n%s", last)
	}
	res, err := Read(st, "webapp merge", ReadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Lessons) != 1 || !strings.Contains(res.Lessons[0].Summary, "no squash") {
		t.Fatalf("lessons = %+v", res.Lessons)
	}
	for _, h := range res.Rows {
		if strings.HasPrefix(h.Row.Key, "lesson:") {
			t.Fatalf("lesson row ranked among rows")
		}
	}
	if len(res.Exceptions) == 0 || res.Exceptions[0].Key != "scope:git" {
		t.Fatalf("exceptions = %+v", res.Exceptions)
	}
	if !strings.Contains(Format(res, FormatOptions{}), "Lessons across past sessions") {
		t.Fatal("Format omits the lessons")
	}
}

func TestUpdateV2FoldsWhenHistoryExceedsBudget(t *testing.T) {
	st := openStore(t)
	seed(t, st)
	d := &dreamer{}
	m, err := NewMaintainer(st, d, Options{Settle: -1, Flush: true, DreamChars: 10, WindowFacts: 2})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.UpdateV2(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(d.prompts["dream"]) != 0 || len(d.prompts["fold"]) == 0 {
		t.Fatalf("dream %d, fold %d: a tiny budget should fold", len(d.prompts["dream"]), len(d.prompts["fold"]))
	}
}

func TestDueIsGeometric(t *testing.T) {
	m := &Maintainer{Opt: Options{}.v2Defaults()}
	h := &rowHistory{dreamed: 10}
	for n, want := range map[int]bool{10: false, 14: false, 15: true} {
		h.episodes = make([]store.ViewEpisode, n)
		if got := m.due(h, false); got != want {
			t.Errorf("n=%d dreamed=10: due=%v, want %v", n, got, want)
		}
	}
	h.episodes = make([]store.ViewEpisode, 11)
	if !m.due(h, true) {
		t.Error("a flush rewrites any row that grew")
	}
}

// synonyms routes each session to its own task key, then merges them.
type synonyms struct{ dreamer }

func (s *synonyms) Generate(prompt string) (string, error) {
	switch {
	case strings.Contains(prompt, "SESSIONS (records"):
		id := sessionHeadRe.FindStringSubmatch(prompt)[1]
		return `{"sessions":[{"session":"` + id + `","outcome":"","keys":["task:fix-` + id + `"],"digest":"d"}]}`, nil
	case strings.Contains(prompt, "NEW KEYS were just proposed"):
		return `{"map":{"task:fix-s2":"task:fix-s1","task:fix-s1":"task:fix-s1","project:nope":"task:fix-s1"}}`, nil
	}
	return s.dreamer.Generate(prompt)
}

func TestUpdateV2MergesSynonymKeys(t *testing.T) {
	st := openStore(t)
	seed(t, st)
	m, err := NewMaintainer(st, &synonyms{}, Options{Settle: -1, Flush: true, EpisodeChars: 100})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.UpdateV2(context.Background()); err != nil {
		t.Fatal(err)
	}
	eps, _ := st.ViewEpisodes("")
	for _, e := range eps {
		if len(e.Keys) != 1 || e.Keys[0] != "task:fix-s1" {
			t.Fatalf("episode %s keys %v, want the merged key", e.Session, e.Keys)
		}
	}
	rows, _ := st.ViewRows("")
	for _, r := range rows {
		if r.Key == "task:fix-s2" {
			t.Fatal("the synonym got a row")
		}
	}
}

func TestRedreamReplaysEpisodes(t *testing.T) {
	st := openStore(t)
	seed(t, st)
	d := &dreamer{}
	m, err := NewMaintainer(st, d, Options{Settle: -1, Flush: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.UpdateV2(context.Background()); err != nil {
		t.Fatal(err)
	}
	episodes := len(d.prompts["episode"])
	d.prompts["dream"] = nil
	n, err := m.Redream(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(d.prompts["episode"]) != episodes {
		t.Fatal("redream read facts")
	}
	first := d.prompts["dream"][0]
	if strings.Contains(first, "digest of s2") {
		t.Fatalf("the first replay step saw a later episode:\n%s", first)
	}
	// The task and project rows are rewritten at one episode, then again
	// at two; scope:git, which only s1 informs, once.
	if n != 5 {
		t.Fatalf("rewrites = %d, want 5", n)
	}
}

func TestEpisodeReplyAcceptsDigestLines(t *testing.T) {
	r, err := parseEpisodeReply(`{"sessions":[{"session":"s1","digest":["a","b"]}]}`)
	if err != nil || string(r.Sessions[0].Digest) != "a\nb" {
		t.Fatalf("%+v %v", r, err)
	}
}

func TestGroupSessionsBatchesSessionlessNotes(t *testing.T) {
	var facts []types.Fact
	for i := 0; i < notesPerEpisode+5; i++ {
		facts = append(facts, types.Fact{ID: types.FactID(fmt.Sprintf("n%d", i)), Content: "a note", Project: "p", Timestamp: t0})
	}
	gs := groupSessions(facts)
	if len(gs) != 2 || len(gs[0].recs) != notesPerEpisode || gs[0].session != "notes-"+t0.Format("2006-01-02")+"-n0" {
		t.Fatalf("groups: %d, first %q with %d", len(gs), gs[0].session, len(gs[0].recs))
	}
}

// familyDreamer assigns families, names evidence, and records prompts.
type familyDreamer struct {
	dreamer
}

var familyHeadRe = regexp.MustCompile(`=== SESSION (\S+) \(task family: (\S+)\) ===`)

func (d *familyDreamer) Generate(prompt string) (string, error) {
	switch {
	case strings.Contains(prompt, "task families of a memory view"):
		d.mu.Lock()
		if d.prompts == nil {
			d.prompts = map[string][]string{}
		}
		d.prompts["families"] = append(d.prompts["families"], prompt)
		d.mu.Unlock()
		return `{"new":[{"key":"task:webapp-merge","description":"merging webapp branches"}],"assign":{"s1":"task:webapp-merge","s2":"task:webapp-merge"}}`, nil
	case strings.Contains(prompt, "SESSIONS (records"):
		d.mu.Lock()
		if d.prompts == nil {
			d.prompts = map[string][]string{}
		}
		d.prompts["episode"] = append(d.prompts["episode"], prompt)
		d.mu.Unlock()
		var parts []string
		for i, m := range familyHeadRe.FindAllStringSubmatch(prompt, -1) {
			outcome := "success"
			if m[1] == "s2" {
				outcome = "failure"
			}
			// Records are numbered across the call: s1 has 0-1, s2 2-3.
			// s1 also names s2's record 2, which must be dropped.
			ev := `{"deliverable":[1],"sources":[0,2]}`
			if i == 1 {
				ev = `{"deliverable":[3],"sources":[2]}`
			}
			parts = append(parts, `{"session":"`+m[1]+`","outcome":"`+outcome+`","keys":["task:something-else","project:webapp"],"digest":"digest of `+m[1]+`","evidence":`+ev+`,"exceptions":[]}`)
		}
		return `{"sessions":[` + strings.Join(parts, ",") + `]}`, nil
	}
	return d.dreamer.Generate(prompt)
}

func TestUpdateV2AssignsFamiliesAndDrills(t *testing.T) {
	st := openStore(t)
	seed(t, st)
	d := &familyDreamer{}
	m, err := NewMaintainer(st, d, Options{Settle: -1, Flush: true, Families: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.UpdateV2(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(d.prompts["families"]) != 1 || !strings.Contains(d.prompts["families"][0], "s1: Please never squash") {
		t.Fatalf("family prompts = %q", d.prompts["families"])
	}
	eps, err := st.ViewEpisodes("")
	if err != nil || len(eps) != 2 {
		t.Fatalf("episodes = %v, %v", eps, err)
	}
	for _, e := range eps {
		if e.Keys[0] != "task:webapp-merge" || contains(e.Keys, "task:something-else") {
			t.Fatalf("%s keys = %v, want only the assigned family", e.Session, e.Keys)
		}
	}
	if got := eps[0].Evidence; len(got.Deliverable) != 1 || got.Deliverable[0] != "f2" || len(got.Sources) != 1 || got.Sources[0] != "f1" {
		t.Fatalf("s1 evidence = %+v, want deliverable f2 and source f1 only", got)
	}
	fs, err := m.families(eps[0].Project)
	if err != nil || len(fs) != 1 || fs[0].Description != "merging webapp branches" {
		t.Fatalf("registry = %+v, %v", fs, err)
	}
	// The family row has a failure, so its rewrite quotes the raw records.
	var drilled string
	for _, p := range d.prompts["dream"] {
		if strings.Contains(p, "keyed task:webapp-merge") && strings.Contains(p, "RAW RECORDS") {
			drilled = p
		}
	}
	if !strings.Contains(drilled, "[deliverable] (llm) Merged the branch") || !strings.Contains(drilled, "Decisive differences:") {
		t.Fatalf("no drilled rewrite of the family row:\n%s", drilled)
	}
	// A second window keeps the registry: s3 continues nothing, and its
	// assignment call sees the registered family.
	addFact(t, st, "f5", "Merge the release branch too.", types.SourceUser, "s3", t0.Add(2*time.Hour))
	if _, err := m.UpdateV2(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := len(d.prompts["families"]); n != 2 || !strings.Contains(d.prompts["families"][1], "task:webapp-merge: merging webapp branches") {
		t.Fatalf("second family prompt lacks the registry: %q", d.prompts["families"][n-1])
	}
}

func TestMergeIDsKeepsTheLatest(t *testing.T) {
	var a []types.FactID
	for i := 0; i < evidenceCap; i++ {
		a = append(a, types.FactID(fmt.Sprint(i)))
	}
	got := mergeIDs(a, []types.FactID{"0", "new"})
	if len(got) != evidenceCap || got[len(got)-1] != "new" || got[0] != "1" {
		t.Fatalf("mergeIDs = %v", got)
	}
}

func TestRedreamOnlyKeysKeepsOtherRows(t *testing.T) {
	st := openStore(t)
	seed(t, st)
	d := &dreamer{}
	m, err := NewMaintainer(st, d, Options{Settle: -1, Flush: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.UpdateV2(context.Background()); err != nil {
		t.Fatal(err)
	}
	eps, err := st.ViewEpisodes("")
	if err != nil || len(eps) == 0 {
		t.Fatalf("episodes = %v, %v", eps, err)
	}
	if err := st.SetViewSummary(eps[0].Project, "project:webapp", "kept text", nil, true); err != nil {
		t.Fatal(err)
	}
	d.prompts["dream"] = nil
	m.Opt.OnlyKeys = map[string]bool{"task:webapp-maintenance": true}
	if _, err := m.Redream(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
	for _, p := range d.prompts["dream"] {
		if !strings.Contains(p, "keyed task:webapp-maintenance") {
			t.Fatalf("redream rewrote a row outside OnlyKeys:\n%s", p)
		}
	}
	rows, err := st.ViewRows("")
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if r.Key == "project:webapp" && r.Summary != "kept text" {
			t.Fatalf("project:webapp = %q, want its text kept", r.Summary)
		}
	}
}
