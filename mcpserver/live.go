package mcpserver

import (
	"log"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/staging"
)

// Live sharing (EXPERIMENTAL): an account whose rules turn on
// `settings: live: true` gets a live scan (staging.LiveScan) at the end
// of each turn, kicked by the write that ends it, instead of waiting for
// the batch sweeper's gates. One live scan per account at a time; a turn
// ending while one runs queues exactly one more. Live scans run on their
// own pool (SHMEM_LIVE_WORKERS, default 16), so batch scans can't delay
// them.

type liveAccount struct {
	scope   RequestScope
	pending bool // a kick arrived and no scan has started for it yet
	running bool
	again   bool
	kicked  time.Time // the earliest kick not yet served
}

type liveRunner struct {
	mu       sync.Mutex
	accounts map[string]*liveAccount
	slots    chan struct{}
	newLLM   func() llm.LLM
	// newMintLLM is the model for minted forms (nil: newLLM's).
	newMintLLM func() llm.LLM
	wg         sync.WaitGroup
}

var lives = &liveRunner{
	accounts: map[string]*liveAccount{},
	slots:    make(chan struct{}, envPositive("SHMEM_LIVE_WORKERS", 16)),
	newLLM: func() llm.LLM {
		if l, err := llm.NewLiveLLMFromEnv(); err == nil {
			return l
		}
		return GetLLM()
	},
	newMintLLM: func() llm.LLM {
		if l, err := llm.NewLiveMintLLMFromEnv(); err == nil && l != nil {
			return l
		}
		return nil
	},
}

func init() { staging.OnLiveShared = bumpShared }

func envPositive(name string, def int) int {
	if n, err := strconv.Atoi(os.Getenv(name)); err == nil && n > 0 {
		return n
	}
	return def
}

// liveDebounce coalesces the writes that end one turn (a push can arrive
// as several batches): SHMEM_LIVE_DEBOUNCE, default 300ms.
func liveDebounce() time.Duration {
	if d, err := time.ParseDuration(os.Getenv("SHMEM_LIVE_DEBOUNCE")); err == nil && d >= 0 {
		return d
	}
	return 300 * time.Millisecond
}

func (r *liveRunner) kick(scope RequestScope) {
	if scope.User == "" || scope.CrossUser || sweepsOff() || scope.Root == "" {
		return
	}
	if !staging.AccountSharingEnabled(scope.Root) || !staging.LiveEnabled(scope.Root) {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	a, ok := r.accounts[scope.Root]
	if !ok {
		a = &liveAccount{scope: RequestScope{Root: scope.Root, User: scope.User}}
		r.accounts[scope.Root] = a
	}
	if a.running {
		a.again = true
		if a.kicked.IsZero() {
			a.kicked = time.Now()
		}
		return
	}
	if a.pending {
		return
	}
	a.pending = true
	a.kicked = time.Now()
	r.wg.Add(1)
	time.AfterFunc(liveDebounce(), func() { r.run(a) })
}

func (r *liveRunner) run(a *liveAccount) {
	defer r.wg.Done()
	r.slots <- struct{}{}
	r.mu.Lock()
	a.pending, a.running = false, true
	kicked := a.kicked
	a.kicked = time.Time{}
	r.mu.Unlock()
	start := time.Now()
	func() {
		defer func() { <-r.slots }()
		defer func() {
			if p := recover(); p != nil {
				log.Printf("shmem: live scan for %s panicked: %v", a.scope.User, p)
			}
		}()
		ws, err := accountWorkspace(a.scope, "shmem-live")
		if err != nil {
			return
		}
		res, tr, err := staging.LiveScan(ws.Pub, r.newLLM(), r.newMintLLM())
		if len(res.AutoShared) > 0 {
			bumpShared()
		}
		log.Printf("shmem: live scan for %s: wait=%s total=%s new=%d ctx=%d classify=%s precheck=%s usage=in:%d out:%d cr:%d cw:%d shared=%d err=%v steps=%q",
			a.scope.User, start.Sub(kicked).Round(time.Millisecond), time.Since(start).Round(time.Millisecond),
			tr.New, tr.Context, tr.Classify.Round(time.Millisecond), tr.PreCheck.Round(time.Millisecond),
			tr.Usage.Input, tr.Usage.Output, tr.Usage.CacheRead, tr.Usage.CacheWrite, len(res.AutoShared), err, tr.Steps)
	}()
	r.mu.Lock()
	a.running = false
	again := a.again
	a.again = false
	if again {
		a.pending = true
		if a.kicked.IsZero() {
			a.kicked = time.Now()
		}
		r.wg.Add(1)
		go r.run(a)
	}
	r.mu.Unlock()
}
