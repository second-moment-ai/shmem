package benchmarks

// A stub for every model the end-to-end harnesses and the asked replay call,
// so a whole answer test runs end to end at no cost: the reader returns a
// fixed reply and the judge a fixed verdict every grader here can parse.
//
//	SHMEM_TEST_STUB_LLM=1   every model built through benchNewLLM and
//	                        benchAnthropicJudge is a stubLLM (the
//	                        LongMemEval study's reader and judge, LoCoMo's
//	                        and BEAM's QA and judge models, and the asked
//	                        replay's ASKED_READER). No request leaves the
//	                        process and no key is read.
//	SHMEM_TEST_STUB_READER_REPLY  The stub reader's reply in place of the
//	                        fixed one, so a dry run can drive a reader
//	                        variant whose later calls depend on the first
//	                        reply (record references, say).
//	SHMEM_TEST_STUB_LOG     JSONL file; each stubbed call appends one line:
//	                        the role ("reader" or "judge"), the model that
//	                        would have answered, the prompt's length in
//	                        bytes and its estimated tokens
//	                        (types.EstimateTokens: bytes / 3.5). Unset logs
//	                        nothing. This is what a cost estimate reads.
//
// The stub's own replies are short and fixed, so the output tokens a real
// model would write are not measured here; a cost estimate has to assume
// them.

import (
	"encoding/json"
	"fmt"
	"os"
	"sync"

	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/types"
)

const (
	stubLLMEnv = "SHMEM_TEST_STUB_LLM"
	stubLogEnv = "SHMEM_TEST_STUB_LOG"
)

// stubReaderReply is the stub reader's whole reply.
const stubReaderReply = "Stub reply: no model was called.\nAnswer: stub"

// stubJudgeReply holds a JSON array and one JSON object, so it parses as a
// verdict for every grader: the LongMemEval and LoCoMo judge ("correct"),
// the BEAM nugget judge ("score"), BEAM's event extraction (the array) and
// event alignment ("index").
const stubJudgeReply = `["stub event"] {"correct": true, "explanation": "stub", "score": 1, "reason": "stub", "index": 0}`

func stubLLMOn() bool { return os.Getenv(stubLLMEnv) == "1" }

// stubLLM answers every prompt with a fixed reply and logs the prompt's
// size. It is a Completer, so Ask sees a finished (untruncated) answer.
type stubLLM struct {
	*llm.MockLLM
	role, model, reply string
}

func newStubLLM(role, model string) *stubLLM {
	reply := stubReaderReply
	if v := os.Getenv("SHMEM_TEST_STUB_READER_REPLY"); v != "" && role == "reader" {
		reply = v
	}
	if role == "judge" {
		reply = stubJudgeReply
	}
	return &stubLLM{MockLLM: llm.NewMockLLM(), role: role, model: model, reply: reply}
}

func (s *stubLLM) CanGenerate() bool { return true }

func (s *stubLLM) Generate(p string) (string, error) {
	c, err := s.Complete(p)
	return c.Text, err
}

func (s *stubLLM) Complete(p string) (llm.Completion, error) {
	stubLogCall(s.role, s.model, p)
	return llm.Completion{Text: s.reply, MaxTokens: 8192}, nil
}

var stubLogMu sync.Mutex

// stubLogCall appends one call to SHMEM_TEST_STUB_LOG.
func stubLogCall(role, model, prompt string) {
	path := os.Getenv(stubLogEnv)
	if path == "" {
		return
	}
	line, _ := json.Marshal(map[string]any{
		"role": role, "model": model, "input_bytes": len(prompt),
		"input_tokens_est": types.EstimateTokens(prompt),
	})
	stubLogMu.Lock()
	defer stubLogMu.Unlock()
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", stubLogEnv, err)
		return
	}
	defer f.Close()
	fmt.Fprintf(f, "%s\n", line)
}

// benchNewLLM is llm.NewLLM, or a stub under SHMEM_TEST_STUB_LLM=1. role
// is "reader" or "judge".
func benchNewLLM(cfg llm.ProviderConfig, role string) (llm.LLM, error) {
	if stubLLMOn() {
		return newStubLLM(role, cfg.Provider+":"+cfg.Model), nil
	}
	return llm.NewLLM(cfg)
}

// benchAnthropicJudge is llm.NewAnthropicLLM for a judge, or a stub under
// SHMEM_TEST_STUB_LLM=1.
func benchAnthropicJudge(model string, maxTokens int) (llm.LLM, error) {
	if stubLLMOn() {
		return newStubLLM("judge", "anthropic:"+model), nil
	}
	return llm.NewAnthropicLLM(model, maxTokens)
}
