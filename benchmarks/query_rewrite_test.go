package benchmarks

// Query expansion (qa.Experiment.QueryExpansion) for the replays, and the
// tool that writes the rewrite cache the replays read.
//
// The replays answer with no model, so they read each question's rewrites
// from a cache directory, REPLAY_REWRITE_DIR: one <id>.json file per
// question holding the question's SHA-256 and the rewrites. A question with
// no cache entry fails the replay.
//
// TestQueryRewriteCache fills that cache with paid calls:
//
//	REWRITE_INPUT   JSONL of {"id", "question"} to rewrite
//	REWRITE_DIR     cache directory (one <id>.json per question)
//	REWRITE_MODEL   Anthropic model (default claude-haiku-5-5)
//	REWRITE_LIMIT   rewrite at most this many missing questions (0 = all)
//	REWRITE_WORKERS parallel calls (default 4)
//
// The key comes from SHMEM_ANTHROPIC_KEY. Each cache file also records the
// call's token usage and wall time. Questions already cached are skipped,
// so a rerun costs nothing.

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/qa"
)

type rewriteEntry struct {
	ID             string   `json:"id"`
	QuestionSHA256 string   `json:"question_sha256"`
	Rewrites       []string `json:"rewrites"`
	Model          string   `json:"model"`
	InputTokens    int64    `json:"input_tokens"`
	OutputTokens   int64    `json:"output_tokens"`
	Millis         int64    `json:"ms"`
}

func questionSHA(q string) string {
	h := sha256.Sum256([]byte(q))
	return hex.EncodeToString(h[:])
}

// queryExpansionFromEnv reads SHMEM_EXP_QUERY_EXPANSION and, when it is
// set, the rewrite cache in REPLAY_REWRITE_DIR, once per process. It returns
// nil when the setting is off. A question with no cache entry counts in
// rewriteMisses, which the replays check after each ask.
func queryExpansionFromEnv(t *testing.T) *qa.QueryExpansion {
	t.Helper()
	qeOnce.Do(func() { qeLoaded, qeErr = loadQueryExpansion() })
	if qeErr != nil {
		t.Fatal(qeErr)
	}
	return qeLoaded
}

var (
	qeOnce        sync.Once
	qeLoaded      *qa.QueryExpansion
	qeErr         error
	rewriteMisses atomic.Int64
)

func loadQueryExpansion() (*qa.QueryExpansion, error) {
	qe, err := qa.ParseQueryExpansion(os.Getenv(qa.QueryExpansionEnv))
	if err != nil {
		return nil, fmt.Errorf("%s: %v", qa.QueryExpansionEnv, err)
	}
	if qe == nil {
		return nil, nil
	}
	dir := os.Getenv("REPLAY_REWRITE_DIR")
	if dir == "" {
		return nil, fmt.Errorf("%s needs REPLAY_REWRITE_DIR (the rewrite cache)", qa.QueryExpansionEnv)
	}
	files, err := filepath.Glob(filepath.Join(dir, "*.json"))
	if err != nil || len(files) == 0 {
		return nil, fmt.Errorf("REPLAY_REWRITE_DIR: no cache files")
	}
	cache := map[string][]string{}
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			return nil, fmt.Errorf("rewrite cache: %v", err)
		}
		var e rewriteEntry
		if err := json.Unmarshal(data, &e); err != nil {
			return nil, fmt.Errorf("rewrite cache %s: %v", filepath.Base(f), err)
		}
		cache[e.QuestionSHA256] = e.Rewrites
	}
	qe.Rewrites = func(q string) []string {
		rs, ok := cache[questionSHA(q)]
		if !ok {
			rewriteMisses.Add(1)
		}
		return rs
	}
	return qe, nil
}

func TestQueryRewriteCache(t *testing.T) {
	in, dir := os.Getenv("REWRITE_INPUT"), os.Getenv("REWRITE_DIR")
	if in == "" || dir == "" {
		t.Skip("set REWRITE_INPUT and REWRITE_DIR")
	}
	key := os.Getenv("SHMEM_ANTHROPIC_KEY")
	if key == "" {
		t.Fatal("SHMEM_ANTHROPIC_KEY is not set")
	}
	model := envOr("REWRITE_MODEL", "claude-haiku-5-5")
	limit, _ := strconv.Atoi(os.Getenv("REWRITE_LIMIT"))
	workers, _ := strconv.Atoi(envOr("REWRITE_WORKERS", "4"))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(in)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	type item struct{ ID, Question string }
	var todo []item
	seen := map[string]bool{}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<24)
	for sc.Scan() {
		var it struct {
			ID       string `json:"id"`
			Question string `json:"question"`
		}
		if err := json.Unmarshal(sc.Bytes(), &it); err != nil {
			t.Fatal(err)
		}
		if it.ID == "" || strings.ContainsAny(it.ID, "/\\") || seen[it.ID] {
			continue
		}
		seen[it.ID] = true
		if _, err := os.Stat(filepath.Join(dir, it.ID+".json")); err == nil {
			continue
		}
		todo = append(todo, item{it.ID, it.Question})
	}
	if limit > 0 && len(todo) > limit {
		todo = todo[:limit]
	}
	t.Logf("%d questions to rewrite with %s", len(todo), model)
	jobs := make(chan item)
	var wg sync.WaitGroup
	var mu sync.Mutex
	var inTok, outTok int64
	failed := 0
	for range max(1, workers) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for it := range jobs {
				e, err := rewriteOnce(key, model, it.Question)
				if err != nil {
					mu.Lock()
					failed++
					mu.Unlock()
					t.Logf("%s: %v", it.ID, err)
					continue
				}
				e.ID = it.ID
				data, _ := json.Marshal(e)
				if err := os.WriteFile(filepath.Join(dir, it.ID+".json"), data, 0o644); err != nil {
					t.Errorf("write: %v", err)
				}
				mu.Lock()
				inTok += e.InputTokens
				outTok += e.OutputTokens
				mu.Unlock()
			}
		}()
	}
	for _, it := range todo {
		jobs <- it
	}
	close(jobs)
	wg.Wait()
	t.Logf("done: %d calls, %d failed, %d input, %d output tokens", len(todo)-failed, failed, inTok, outTok)
	if failed > 0 {
		t.Errorf("%d calls failed", failed)
	}
}

// rewriteOnce makes one Messages call with qa.QueryRewritePrompt.
func rewriteOnce(key, model, question string) (rewriteEntry, error) {
	req := map[string]any{
		"model":      model,
		"max_tokens": 300,
		"messages":   []map[string]any{{"role": "user", "content": qa.QueryRewritePrompt(question)}},
	}
	if llm.SupportsTemperature(model) {
		req["temperature"] = 0
	}
	body, _ := json.Marshal(req)
	var last error
	for attempt := range 4 {
		if attempt > 0 {
			time.Sleep(time.Duration(1<<attempt) * time.Second)
		}
		hreq, _ := http.NewRequest("POST", "https://api.anthropic.com/v1/messages", bytes.NewReader(body))
		hreq.Header.Set("x-api-key", key)
		hreq.Header.Set("anthropic-version", "2023-06-01")
		hreq.Header.Set("content-type", "application/json")
		start := time.Now()
		resp, err := http.DefaultClient.Do(hreq)
		if err != nil {
			last = fmt.Errorf("transport error")
			continue
		}
		data, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		ms := time.Since(start).Milliseconds()
		if resp.StatusCode != http.StatusOK {
			var e struct {
				Error struct {
					Type    string `json:"type"`
					Message string `json:"message"`
				} `json:"error"`
			}
			_ = json.Unmarshal(data, &e)
			last = fmt.Errorf("status %d: %s: %s", resp.StatusCode, e.Error.Type, e.Error.Message)
			if resp.StatusCode == 429 || resp.StatusCode >= 500 {
				continue
			}
			return rewriteEntry{}, last
		}
		var msg struct {
			Model   string `json:"model"`
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
			Usage struct {
				InputTokens  int64 `json:"input_tokens"`
				OutputTokens int64 `json:"output_tokens"`
			} `json:"usage"`
		}
		if err := json.Unmarshal(data, &msg); err != nil {
			return rewriteEntry{}, fmt.Errorf("decode: %v", err)
		}
		text := ""
		for _, c := range msg.Content {
			if c.Type == "text" {
				text += c.Text
			}
		}
		return rewriteEntry{
			QuestionSHA256: questionSHA(question), Rewrites: qa.ParseQueryRewrites(text), Model: msg.Model,
			InputTokens: msg.Usage.InputTokens, OutputTokens: msg.Usage.OutputTokens, Millis: ms,
		}, nil
	}
	return rewriteEntry{}, last
}
