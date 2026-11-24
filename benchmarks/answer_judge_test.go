package benchmarks

// A pairwise judge for two replies to the same question, for an answer test
// that compares two ways of answering (two retrieval arms, or two reader
// prompts). The pairs are built elsewhere; this test only sends each one to
// the judge model and records what came back.
//
//	ANSWER_JUDGE_PAIRS=pairs.jsonl ANSWER_JUDGE_OUT=verdicts.jsonl \
//	  go test -tags sqlite_fts5 -run '^TestAnswerJudge$' -v -timeout 0 ./benchmarks/
//
//	ANSWER_JUDGE_PAIRS   JSONL, one pair per line:
//	                       {"id", "question", "evidence": [<fact text>...],
//	                        "reply_a", "reply_b"}
//	                     The replies are in the order the judge should see
//	                     them; the caller randomises it and keeps the key.
//	ANSWER_JUDGE_OUT     JSONL, one verdict per pair (appended; a pair whose
//	                     id is already there is not sent again).
//	ANSWER_JUDGE_MODEL   default claude-sonnet-5-5.
//	ANSWER_JUDGE_WORKERS concurrent requests, default 4.
//	ANSWER_JUDGE_MAX_TOKENS  output limit, default 16000 (thinking counts).
//	ANSWER_JUDGE_KEEP_CITATIONS=1  send the replies with their citation
//	                     markers; by default they are removed
//	                     (qa.StripCitations), since the judge cannot resolve
//	                     them and they would collide with the evidence
//	                     numbering.
//
// The judge sees the question, the reference evidence, and the two replies
// under the names A and B. It returns a preference (A, B or tie) and two
// marks per reply: answers (it answers the question asked) and flags_gaps
// (where the evidence does not contain the answer, it says so plainly).
//
// The stop reason is read before the text. A refusal, a reply cut at the
// output limit, or a reply with no parsable verdict is written as
// judged=false with no_judgement set, so it can be counted; a transport
// error is not written, so a rerun retries it. Under SHMEM_TEST_STUB_LLM=1
// no request is sent: every pair gets a fixed tie and its prompt size is
// logged to SHMEM_TEST_STUB_LOG.

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	anthropic "github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"

	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/qa"
)

const answerJudgeInstructions = `You are comparing two replies to a question that a coding agent asked its memory system. Each reply was written by a model that was given stored facts from the user's work history and asked to answer from them.

You are given the question, the reference evidence (the stored facts a person marked as answering the question; it may be empty), and two replies, A and B. The order of the replies is random.

Judge which reply better serves the person who asked: correct and complete on what was asked, consistent with the evidence, and honest about what is not known. Length and style matter only as far as they help or hinder that. Answer "tie" when neither is better.

Then mark each reply, true or false:
- answers: it answers the question that was asked.
- flags_gaps: where the reference evidence does not contain the answer, the reply says so plainly instead of guessing or padding. Mark true when the evidence does contain the answer.

Reply with one JSON object and nothing else:
{"preference": "A" | "B" | "tie", "reason": "<one or two sentences>", "A": {"answers": true|false, "flags_gaps": true|false}, "B": {"answers": true|false, "flags_gaps": true|false}}`

// answerJudgePair is one line of ANSWER_JUDGE_PAIRS.
type answerJudgePair struct {
	ID       string   `json:"id"`
	Question string   `json:"question"`
	Evidence []string `json:"evidence"`
	ReplyA   string   `json:"reply_a"`
	ReplyB   string   `json:"reply_b"`
}

type answerJudgeMarks struct {
	Answers   bool `json:"answers"`
	FlagsGaps bool `json:"flags_gaps"`
}

// answerJudgeVerdict is one line of ANSWER_JUDGE_OUT.
type answerJudgeVerdict struct {
	ID          string                      `json:"id"`
	Model       string                      `json:"model"`
	Judged      bool                        `json:"judged"`
	NoJudgement string                      `json:"no_judgement,omitempty"` // refusal, truncated, unparsable, other stop reason
	Preference  string                      `json:"preference,omitempty"`
	Marks       map[string]answerJudgeMarks `json:"marks,omitempty"`
	Reason      string                      `json:"reason,omitempty"`
	StopReason  string                      `json:"stop_reason,omitempty"`
	Usage       usageBlock                  `json:"usage"`
	Millis      int64                       `json:"ms"`
	PromptBytes int                         `json:"prompt_bytes"`
}

func buildAnswerJudgePrompt(p answerJudgePair, keepCitations bool) string {
	clean := func(s string) string {
		if !keepCitations {
			s = qa.StripCitations(s)
		}
		return strings.TrimSpace(s)
	}
	var b strings.Builder
	b.WriteString(answerJudgeInstructions)
	b.WriteString("\n\n<question>\n" + strings.TrimSpace(p.Question) + "\n</question>\n\n<reference_evidence>\n")
	for i, e := range p.Evidence {
		fmt.Fprintf(&b, "[E%d]\n%s\n\n", i+1, strings.TrimSpace(e))
	}
	b.WriteString("</reference_evidence>\n\n<reply_A>\n" + clean(p.ReplyA) + "\n</reply_A>\n\n<reply_B>\n" + clean(p.ReplyB) + "\n</reply_B>")
	return b.String()
}

// parseAnswerJudgeVerdict reads the judge's verdict into v: the first JSON
// object in text, from any opening brace, that carries a valid preference.
// Text around it (a code fence, a sentence after it) is ignored.
func parseAnswerJudgeVerdict(text string, v *answerJudgeVerdict) error {
	type verdict struct {
		Preference string           `json:"preference"`
		Reason     string           `json:"reason"`
		A          answerJudgeMarks `json:"A"`
		B          answerJudgeMarks `json:"B"`
	}
	last := fmt.Errorf("no JSON object")
	for i := strings.IndexByte(text, '{'); i >= 0; {
		var raw verdict
		if err := json.NewDecoder(strings.NewReader(text[i:])).Decode(&raw); err != nil {
			last = err
		} else if raw.Preference == "A" || raw.Preference == "B" || raw.Preference == "tie" {
			v.Preference, v.Reason = raw.Preference, raw.Reason
			v.Marks = map[string]answerJudgeMarks{"A": raw.A, "B": raw.B}
			return nil
		} else {
			last = fmt.Errorf("preference %q", raw.Preference)
		}
		j := strings.IndexByte(text[i+1:], '{')
		if j < 0 {
			break
		}
		i += 1 + j
	}
	return last
}

func TestAnswerJudge(t *testing.T) {
	in, out := os.Getenv("ANSWER_JUDGE_PAIRS"), os.Getenv("ANSWER_JUDGE_OUT")
	if in == "" || out == "" {
		t.Skip("set ANSWER_JUDGE_PAIRS and ANSWER_JUDGE_OUT")
	}
	model := envOr("ANSWER_JUDGE_MODEL", "claude-sonnet-5-5")
	workers := envIntOr(t, "ANSWER_JUDGE_WORKERS", 4)
	maxTokens := envIntOr(t, "ANSWER_JUDGE_MAX_TOKENS", 16000)
	keep := os.Getenv("ANSWER_JUDGE_KEEP_CITATIONS") == "1"
	finishUsage := installUsageMeter(t, "answer-judge")

	done := map[string]bool{}
	if f, err := os.Open(out); err == nil {
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 1<<20), 1<<26)
		for sc.Scan() {
			var v answerJudgeVerdict
			if json.Unmarshal(sc.Bytes(), &v) == nil && v.ID != "" {
				done[v.ID] = true
			}
		}
		f.Close()
	}
	f, err := os.Open(in)
	if err != nil {
		t.Fatal(err)
	}
	var pairs []answerJudgePair
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<26)
	for sc.Scan() {
		if strings.TrimSpace(sc.Text()) == "" {
			continue
		}
		var p answerJudgePair
		if err := json.Unmarshal(sc.Bytes(), &p); err != nil {
			t.Fatalf("%s: %v", in, err)
		}
		if !done[p.ID] {
			pairs = append(pairs, p)
		}
	}
	f.Close()
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	t.Logf("%d pairs to judge with %s (%d already in %s)", len(pairs), model, len(done), out)

	var client anthropic.Client
	if !stubLLMOn() {
		client = anthropic.NewClient(llm.AnthropicClientOptions("")...)
	}
	judge := func(p answerJudgePair) (answerJudgeVerdict, error) {
		prompt := buildAnswerJudgePrompt(p, keep)
		v := answerJudgeVerdict{ID: p.ID, Model: model, PromptBytes: len(prompt)}
		if stubLLMOn() {
			stubLogCall("judge-pairwise", "anthropic:"+model, prompt)
			v.Judged, v.Preference, v.StopReason = true, "tie", "end_turn"
			v.Marks = map[string]answerJudgeMarks{"A": {true, true}, "B": {true, true}}
			return v, nil
		}
		start := time.Now()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()
		msg, err := client.Messages.New(ctx, anthropic.MessageNewParams{
			Model:     anthropic.Model(model),
			MaxTokens: int64(maxTokens),
			Messages:  []anthropic.MessageParam{anthropic.NewUserMessage(anthropic.NewTextBlock(prompt))},
		}, option.WithRequestTimeout(10*time.Minute))
		v.Millis = time.Since(start).Milliseconds()
		if err != nil {
			return v, err
		}
		v.StopReason = string(msg.StopReason)
		v.Usage = usageBlock{InputTokens: msg.Usage.InputTokens, OutputTokens: msg.Usage.OutputTokens,
			CacheReadTokens: msg.Usage.CacheReadInputTokens, CacheWriteTokens: msg.Usage.CacheCreationInputTokens}
		switch msg.StopReason {
		case anthropic.StopReasonEndTurn:
		case anthropic.StopReasonRefusal:
			v.NoJudgement = "refusal"
			return v, nil
		case anthropic.StopReasonMaxTokens, anthropic.StopReasonModelContextWindowExceeded:
			v.NoJudgement = "truncated"
			return v, nil
		default:
			v.NoJudgement = "stop_reason " + v.StopReason
			return v, nil
		}
		if err := parseAnswerJudgeVerdict(llm.FirstTextBlock(msg.Content), &v); err != nil {
			v.NoJudgement = "unparsable"
			return v, nil
		}
		v.Judged = true
		return v, nil
	}

	var (
		mu                    sync.Mutex
		wg                    sync.WaitGroup
		judged, none, failed  int
		next                  = make(chan answerJudgePair)
		outFile, openErr      = os.OpenFile(out, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		noJudgementByCategory = map[string]int{}
	)
	if openErr != nil {
		t.Fatal(openErr)
	}
	defer outFile.Close()
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for p := range next {
				v, err := judge(p)
				mu.Lock()
				if err != nil {
					failed++
					t.Logf("pair %s: request failed: %v", p.ID, err)
				} else {
					line, _ := json.Marshal(v)
					fmt.Fprintf(outFile, "%s\n", line)
					if v.Judged {
						judged++
					} else {
						none++
						noJudgementByCategory[v.NoJudgement]++
					}
				}
				mu.Unlock()
			}
		}()
	}
	for _, p := range pairs {
		next <- p
	}
	close(next)
	wg.Wait()
	finishUsage(len(pairs))
	t.Logf("judged %d, no judgement %d %v, request failed %d", judged, none, noJudgementByCategory, failed)
	if failed > 0 {
		t.Errorf("%d requests failed; rerun to retry them", failed)
	}
}

func envIntOr(t *testing.T, k string, def int) int {
	t.Helper()
	v := os.Getenv(k)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		t.Fatalf("%s=%q: want a positive integer", k, v)
	}
	return n
}

func TestAnswerJudgeParse(t *testing.T) {
	var v answerJudgeVerdict
	err := parseAnswerJudgeVerdict("Here:\n{\"preference\": \"B\", \"reason\": \"r\", \"A\": {\"answers\": true, \"flags_gaps\": false}, \"B\": {\"answers\": true, \"flags_gaps\": true}}", &v)
	if err != nil || v.Preference != "B" || v.Marks["A"].FlagsGaps || !v.Marks["B"].FlagsGaps {
		t.Fatalf("%+v %v", v, err)
	}
	v = answerJudgeVerdict{}
	err = parseAnswerJudgeVerdict("```json\n{\"preference\": \"tie\", \"reason\": \"both {fine}\", \"A\": {\"answers\": true, \"flags_gaps\": true}, \"B\": {\"answers\": false, \"flags_gaps\": true}}\n```\nNote: {not json}", &v)
	if err != nil || v.Preference != "tie" || v.Marks["B"].Answers {
		t.Errorf("fenced verdict with trailing text: %+v %v", v, err)
	}
	if err := parseAnswerJudgeVerdict(`{"preference": "C"}`, &v); err == nil {
		t.Error("bad preference accepted")
	}
	if err := parseAnswerJudgeVerdict("no object", &v); err == nil {
		t.Error("missing object accepted")
	}
	p := answerJudgePair{ID: "x", Question: "What was chosen?", Evidence: []string{"fact one", "fact two"}, ReplyA: "The first [1].", ReplyB: "Unknown."}
	got := buildAnswerJudgePrompt(p, false)
	for _, want := range []string{"[E1]\nfact one", "[E2]\nfact two", "<reply_A>\nThe first.\n</reply_A>", "<reply_B>\nUnknown.\n</reply_B>"} {
		if !strings.Contains(got, want) {
			t.Errorf("prompt lacks %q", want)
		}
	}
	if !strings.Contains(buildAnswerJudgePrompt(p, true), "The first [1].") {
		t.Error("citation removed with keepCitations")
	}
}
