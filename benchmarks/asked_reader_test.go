package benchmarks

// A real reader for the asked replay, and a per-question reader prompt.
//
// By default the asked replay asks with a constant reader (replayReader):
// retrieval runs as in production and no model is called. ASKED_READER puts
// a model in its place, so each record also carries the reply a user of
// `shmem ask` would have read. The facts sent, their order and the prompt
// Ask builds are unchanged; only the answer is new.
//
//	ASKED_READER       <provider>:<model> (as llm.NewLLM takes them, e.g.
//	                   anthropic:claude-haiku-5-5), or "stub" for the fixed
//	                   reply of stub_llm_test.go. Under
//	                   SHMEM_TEST_STUB_LLM=1 every reader is the stub. The
//	                   output limit is the QA path's (llm.QAMaxTokens,
//	                   SHMEM_QA_MAX_TOKENS). A real provider meters its
//	                   usage to SHMEM_TEST_USAGE_OUT when that is set.
//	ASKED_PROMPT_DIR   Directory; each record's final reader prompt is
//	                   written there as <id>-<arm>.txt, and the record
//	                   carries its path (prompt_file). Private: it holds
//	                   the facts sent.
//	ASKED_PROMPT_MAP   A JSON object mapping a label template (the record's
//	                   label.templates) to a prompt template file, a path
//	                   relative to the map file:
//
//	                       {"<template label>": "<prompt file>", ...}
//
//	                   A record whose templates include a mapped label (the
//	                   first in its own order) is asked with that prompt in
//	                   place of Ask's; others keep Ask's, with
//	                   prompt_template empty. Needs ASKED_READER.
//
// A prompt template file is plain text with these placeholders:
//
//	{{context}}       the facts exactly as Ask formatted them for its own
//	                  prompt (required, once)
//	{{question}}      the question (required, once)
//	{{anti_refusal}}  the production prompts' anti-refusal clause, verbatim
//	                  (required, once)
//	{{today}}         the date line's date, YYYY/MM/DD (optional)
//	{{citations}}     the production prompt's instructions to cite the
//	                  numbered records, verbatim (optional; without it the
//	                  reader is not asked to cite)
//
// So a candidate prompt changes the instructions only: the facts, their
// formatting and the anti-refusal clause stay those of production.
//
// With a reader, records also carry: question, reader, reply (the whole reply, as
// `shmem ask` prints it: Result.RawResponse with its notes), answer (the
// one-line cut, Result.Answer), truncated, prompt_tokens and prompt_bytes
// (types.EstimateTokens of the prompt sent, and its length), call_tokens
// (each call's estimate, when the reader made more than one), cited_ids
// (the fact each citation marker names, in marker order), prompt_template
// and evidence_facts (each evidence fact's text in the as-of store, or its
// first twin's when the fact itself is gone), for a judge.

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/qa"
	"github.com/second-moment-ai/shmem/internal/types"
)

// askedReaderSetup is one run's reader: the model client, the prompt
// templates by label, and where prompts are written.
type askedReaderSetup struct {
	name      string
	base      llm.LLM
	templates map[string]string // label -> template text
	promptDir string
}

// askedReaderFromEnv reads ASKED_READER, ASKED_PROMPT_MAP and
// ASKED_PROMPT_DIR. It returns nil when ASKED_READER is unset (the constant
// reader). Call it before any other client is built when a usage meter is
// installed.
func askedReaderFromEnv(t *testing.T) *askedReaderSetup {
	t.Helper()
	spec := os.Getenv("ASKED_READER")
	if spec == "" {
		for _, k := range []string{"ASKED_PROMPT_MAP", "ASKED_PROMPT_DIR"} {
			if os.Getenv(k) != "" {
				t.Fatalf("%s needs ASKED_READER", k)
			}
		}
		return nil
	}
	r := &askedReaderSetup{name: spec, promptDir: os.Getenv("ASKED_PROMPT_DIR")}
	if spec == "stub" || stubLLMOn() {
		r.base = newStubLLM("reader", spec)
	} else {
		provider, model, ok := strings.Cut(spec, ":")
		if !ok || provider == "" || model == "" {
			t.Fatalf("ASKED_READER=%q: want <provider>:<model> or stub", spec)
		}
		l, err := llm.NewLLM(llm.ProviderConfig{Provider: provider, Model: model, MaxTokens: llm.QAMaxTokens(), Role: llm.RoleQA})
		if err != nil {
			t.Fatalf("ASKED_READER=%q: %v", spec, err)
		}
		r.base = l
	}
	if r.promptDir != "" {
		if err := os.MkdirAll(r.promptDir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if p := os.Getenv("ASKED_PROMPT_MAP"); p != "" {
		tm, err := loadPromptMap(p)
		if err != nil {
			t.Fatalf("ASKED_PROMPT_MAP: %v", err)
		}
		r.templates = tm
	}
	return r
}

// loadPromptMap reads a label -> template file map and checks every
// template's placeholders.
func loadPromptMap(path string) (map[string]string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var m map[string]string
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("%s: %v", path, err)
	}
	if len(m) == 0 {
		return nil, fmt.Errorf("%s maps no label", path)
	}
	out := map[string]string{}
	for label, file := range m {
		if !filepath.IsAbs(file) {
			file = filepath.Join(filepath.Dir(path), file)
		}
		text, err := os.ReadFile(file)
		if err != nil {
			return nil, fmt.Errorf("label %q: %v", label, err)
		}
		if err := checkPromptTemplate(string(text)); err != nil {
			return nil, fmt.Errorf("label %q (%s): %v", label, file, err)
		}
		out[label] = string(text)
	}
	return out, nil
}

func checkPromptTemplate(text string) error {
	for _, ph := range []string{"{{context}}", "{{question}}", "{{anti_refusal}}"} {
		if n := strings.Count(text, ph); n != 1 {
			return fmt.Errorf("%s appears %d times, want once", ph, n)
		}
	}
	return nil
}

var (
	antiRefusalOnce sync.Once
	antiRefusalText string
	citationOnce    sync.Once
	citationText    string
)

// readerCitationClause is the citation guidance the production prompt
// carries after the anti-refusal clause, read back from qa.BuildCitedPrompt
// as readerAntiRefusalClause reads the clause.
func readerCitationClause() string {
	citationOnce.Do(func() {
		clause := readerAntiRefusalClause()
		p := qa.BuildCitedPrompt("\x00q", "\x00c", qa.QuestionPreference, "", false)
		i, end := strings.Index(p, clause+"\n\n"), strings.Index(p, "\n\nContext:\n")
		if clause != "" && i >= 0 && end > i+len(clause)+2 {
			citationText = p[i+len(clause)+2 : end]
		}
	})
	return citationText
}

// readerAntiRefusalClause is the anti-refusal clause the production
// prompts carry, read back from qa.BuildPrompt: the chat preference prompt
// with no date puts it alone between a blank line and the context.
func readerAntiRefusalClause() string {
	antiRefusalOnce.Do(func() {
		p := qa.BuildPrompt("\x00q", "\x00c", qa.QuestionPreference, "", false)
		start, end := strings.Index(p, "\n\n\n"), strings.Index(p, "\n\nContext:\n")
		if start >= 0 && end > start+3 {
			antiRefusalText = p[start+3 : end]
		}
	})
	return antiRefusalText
}

// promptContext is the formatted context inside a prompt qa.BuildPrompt
// built for question: every prompt type ends with the context block and
// then the question.
func promptContext(prompt, question string) (string, error) {
	const open = "\n\nContext:\n"
	i := strings.Index(prompt, open)
	j := strings.LastIndex(prompt, "\n\nQuestion: "+question)
	if i < 0 || j < i+len(open) {
		return "", fmt.Errorf("no context block before the question in the reader prompt")
	}
	return prompt[i+len(open) : j], nil
}

// applyPromptTemplate rebuilds prompt from tmpl with its context, the
// question, the date and the anti-refusal clause.
func applyPromptTemplate(tmpl, prompt, question, today string) (string, error) {
	ctx, err := promptContext(prompt, question)
	if err != nil {
		return "", err
	}
	clause := readerAntiRefusalClause()
	if clause == "" || !strings.Contains(prompt, clause) {
		return "", fmt.Errorf("the reader prompt does not carry the anti-refusal clause")
	}
	// Context last, so text inside the facts is never read as a placeholder.
	r := strings.NewReplacer("{{question}}", question, "{{anti_refusal}}", clause, "{{today}}", today, "{{citations}}", readerCitationClause())
	before, after, _ := strings.Cut(tmpl, "{{context}}")
	return r.Replace(before) + ctx + r.Replace(after), nil
}

// askedPromptReader is one record's reader: it applies the record's prompt
// template, if any, and keeps the prompt sent.
type askedPromptReader struct {
	llm.LLM
	tmpl, question, today string
	prompt                string
	// calls holds every prompt sent, in order; a reader variant may make
	// more than one call per answer.
	calls []string
}

func (r *askedPromptReader) Generate(p string) (string, error) {
	c, err := r.Complete(p)
	return c.Text, err
}

func (r *askedPromptReader) Complete(p string) (llm.Completion, error) {
	return r.CompleteWithLimit(p, 0)
}

// CompleteWithLimit passes a per-call output limit through to the model
// client (0 keeps the client's own), so a multi-call reader's later call
// runs under the limit it asked for.
func (r *askedPromptReader) CompleteWithLimit(p string, maxTokens int) (llm.Completion, error) {
	// A template rewrites Ask's own answering prompt, which is the first
	// call; a later call of a multi-call reader goes out as built.
	if r.tmpl != "" && len(r.calls) == 0 {
		np, err := applyPromptTemplate(r.tmpl, p, r.question, r.today)
		if err != nil {
			return llm.Completion{}, err
		}
		p = np
	}
	r.prompt = p
	r.calls = append(r.calls, p)
	if maxTokens > 0 {
		return llm.CompleteWithLimit(r.LLM, p, maxTokens)
	}
	return llm.CompleteOrGenerate(r.LLM, p)
}

func (r *askedPromptReader) CanGenerate() bool { return true }

// forRecord is rec's reader and the label of the template it uses ("" for
// Ask's own prompt).
func (s *askedReaderSetup) forRecord(rec askedRecord) (*askedPromptReader, string) {
	r := &askedPromptReader{LLM: s.base, question: rec.Question, today: rec.cutoff.Format("2006/01/02")}
	for _, l := range rec.Label.Templates {
		if t, ok := s.templates[l]; ok {
			r.tmpl = t
			return r, l
		}
	}
	return r, ""
}

// askedFactText is one evidence fact's text, for a judge.
type askedFactText struct {
	ID      string `json:"id"`
	From    string `json:"from,omitempty"` // the twin read when the fact is gone
	Content string `json:"content"`
	Missing bool   `json:"missing,omitempty"`
}

// fillAskedReply copies the reader's outcome into o.
func (s *askedReaderSetup) fillAskedReply(t *testing.T, mdb *db.MemoryDB, rec askedRecord, twins map[string][]string, r *askedPromptReader, label string, res qa.Result, o *askedOut) {
	t.Helper()
	o.Question = rec.Question
	o.Reader, o.Reply, o.Answer, o.Truncated = s.name, res.RawResponse, res.Answer, res.Truncated
	o.PromptTemplate = label
	o.PromptTokens, o.PromptBytes = types.EstimateTokens(r.prompt), len(r.prompt)
	if len(r.calls) > 1 {
		for _, c := range r.calls {
			o.CallTokens = append(o.CallTokens, types.EstimateTokens(c))
		}
	}
	o.CitedIDs = []string{}
	for _, c := range res.Citations {
		o.CitedIDs = append(o.CitedIDs, c.FactID)
	}
	if s.promptDir != "" && r.prompt != "" {
		path := filepath.Join(s.promptDir, rec.ID+"-"+o.Arm+".txt")
		if err := os.WriteFile(path, []byte(r.prompt), 0o600); err != nil {
			t.Fatal(err)
		}
		o.PromptFile = path
		if len(r.calls) > 1 {
			// Every call of a multi-call reader, numbered from 1; the
			// last is also prompt_file.
			for i, c := range r.calls {
				cp := filepath.Join(s.promptDir, fmt.Sprintf("%s-%s-call%d.txt", rec.ID, o.Arm, i+1))
				if err := os.WriteFile(cp, []byte(c), 0o600); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	o.EvidenceFacts = []askedFactText{}
	for _, id := range rec.Label.Evidence {
		ft := askedFactText{ID: id, Missing: true}
		for _, cand := range append([]string{id}, twins[id]...) {
			fs, err := mdb.Store.GetMany([]types.FactID{types.FactID(cand)})
			if err == nil && len(fs) > 0 {
				ft.Content, ft.Missing = fs[0].Content, false
				if cand != id {
					ft.From = cand
				}
				break
			}
		}
		o.EvidenceFacts = append(o.EvidenceFacts, ft)
	}
}

func TestReaderAntiRefusalClause(t *testing.T) {
	clause := readerAntiRefusalClause()
	if len(clause) < 100 || strings.Contains(clause, "Context:") {
		t.Fatalf("clause read back wrongly: %q", clause)
	}
	for _, qt := range []qa.QuestionType{qa.QuestionDefault, qa.QuestionTemporal, qa.QuestionAggregative, qa.QuestionPreference, qa.QuestionKnowledgeUpdate} {
		for _, concise := range []bool{false, true} {
			p := qa.BuildPrompt("What did we decide?", "[2026-01-01] a fact", qt, "2026/01/02", concise)
			if !strings.Contains(p, clause) {
				t.Errorf("%s concise=%t: prompt lacks the clause", qt, concise)
			}
			ctx, err := promptContext(p, "What did we decide?")
			if err != nil || ctx != "[2026-01-01] a fact" {
				t.Errorf("%s concise=%t: context %q, %v", qt, concise, ctx, err)
			}
		}
	}
}

func TestApplyPromptTemplate(t *testing.T) {
	q := "What is the plan?"
	ctx := "[2026-01-01] {{question}} is literal text in a fact"
	prod := qa.BuildPrompt(q, ctx, qa.QuestionDefault, "2026/01/02", false)
	tmpl := "Plan questions.\nToday is {{today}}.\n{{anti_refusal}}\n\nContext:\n{{context}}\n\nQuestion: {{question}}\nAnswer:"
	if err := checkPromptTemplate(tmpl); err != nil {
		t.Fatal(err)
	}
	got, err := applyPromptTemplate(tmpl, prod, q, "2026/01/02")
	if err != nil {
		t.Fatal(err)
	}
	want := "Plan questions.\nToday is 2026/01/02.\n" + readerAntiRefusalClause() + "\n\nContext:\n" + ctx + "\n\nQuestion: " + q + "\nAnswer:"
	if got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
	cited := strings.Replace(tmpl, "{{anti_refusal}}", "{{anti_refusal}}\n\n{{citations}}", 1)
	if got, err := applyPromptTemplate(cited, prod, q, "2026/01/02"); err != nil || !strings.Contains(got, readerCitationClause()) || len(readerCitationClause()) < 50 {
		t.Errorf("citations placeholder: %v, clause %q", err, readerCitationClause())
	}
	if err := checkPromptTemplate("{{context}} {{question}}"); err == nil {
		t.Error("template without the anti-refusal clause accepted")
	}

	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "plan.txt"), []byte(tmpl), 0o600)
	os.WriteFile(filepath.Join(dir, "map.json"), []byte(`{"plan": "plan.txt"}`), 0o600)
	m, err := loadPromptMap(filepath.Join(dir, "map.json"))
	if err != nil || m["plan"] != tmpl {
		t.Fatalf("map: %v %v", m, err)
	}
	s := &askedReaderSetup{templates: m}
	var rec askedRecord
	rec.Question = q
	rec.Label.Templates = []string{"other", "plan"}
	if _, label := s.forRecord(rec); label != "plan" {
		t.Errorf("label %q, want plan", label)
	}
	rec.Label.Templates = []string{"other"}
	if r, label := s.forRecord(rec); label != "" || r.tmpl != "" {
		t.Errorf("unmapped record got template %q", label)
	}
}

func TestAskedPromptReaderCalls(t *testing.T) {
	q := "What is the plan?"
	prod := qa.BuildPrompt(q, "[2026-01-01] a fact", qa.QuestionDefault, "2026/01/02", false)
	tmpl := "Custom.\n{{anti_refusal}}\n\nContext:\n{{context}}\n\nQuestion: {{question}}\nAnswer:"
	r := &askedPromptReader{LLM: newStubLLM("reader", "stub"), tmpl: tmpl, question: q, today: "2026/01/02"}
	if _, err := r.Complete(prod); err != nil {
		t.Fatal(err)
	}
	// A second call is not a production prompt; the template must not
	// be applied to it.
	if _, err := r.Complete("second call"); err != nil {
		t.Fatal(err)
	}
	if len(r.calls) != 2 || !strings.HasPrefix(r.calls[0], "Custom.") || r.calls[1] != "second call" || r.prompt != "second call" {
		t.Fatalf("calls = %q, prompt = %q", r.calls, r.prompt)
	}
}

func TestStubReaderReplyOverride(t *testing.T) {
	t.Setenv("SHMEM_TEST_STUB_READER_REPLY", "⟦2⟧")
	if got, _ := newStubLLM("reader", "stub").Generate("p"); got != "⟦2⟧" {
		t.Fatalf("reader reply %q", got)
	}
	if got, _ := newStubLLM("judge", "stub").Generate("p"); got != stubJudgeReply {
		t.Fatalf("judge reply %q", got)
	}
}
