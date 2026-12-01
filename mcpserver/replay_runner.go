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

// History replays (scan_shares with since) run on their own workers, not
// the sweeps: a history is hundreds of windows, and one sweep at a time
// would take it a day. A replay's range is cut into segments, and
// replayWorkers of them run side by side, each a window at a time, until
// every segment is finished. A segment's progress is saved after each
// window, so a restart resumes it: the account's next write (or replay
// request) starts the workers again.

// replayWorkers is how many segments of one account's replay run at
// once: SHMEM_REPLAY_WORKERS, default 8.
func replayWorkers() int {
	if n, err := strconv.Atoi(os.Getenv("SHMEM_REPLAY_WORKERS")); err == nil && n > 0 {
		return n
	}
	return 8
}

// replaySegmentsPerWorker cuts a replay finer than its workers, so a
// worker that finishes a quiet stretch early takes another.
const replaySegmentsPerWorker = 4

// replayRetry is the pause after a failed window; replayMaxFailures in a
// row stops a worker, leaving the segment for the next start.
const (
	replayRetry       = time.Minute
	replayMaxFailures = 5
)

type replayRunner struct {
	mu      sync.Mutex
	running map[string]bool // account roots with workers running
	wg      sync.WaitGroup  // for tests
	newLLM  func() llm.LLM
	scan    func(sharingWorkspace, llm.LLM, int) (staging.ScanResult, error)
	retry   time.Duration
}

var replays = &replayRunner{
	running: map[string]bool{},
	newLLM:  func() llm.LLM { return sweeps.newLLM() },
	scan: func(ws sharingWorkspace, l llm.LLM, seg int) (staging.ScanResult, error) {
		return staging.ScanReplaySegment(ws.Pub, l, seg)
	},
	retry: replayRetry,
}

// ensure starts workers on the account's active replay, unless they are
// running already or there is none.
func (rr *replayRunner) ensure(scope RequestScope) {
	if scope.Root == "" || sweepsOff() {
		return
	}
	r := staging.Replay(scope.Root)
	if r == nil || len(r.Pending()) == 0 {
		return
	}
	rr.mu.Lock()
	if rr.running[scope.Root] {
		rr.mu.Unlock()
		return
	}
	rr.running[scope.Root] = true
	rr.mu.Unlock()

	ws, err := accountWorkspace(RequestScope{Root: scope.Root, User: scope.User}, "shmem-replay")
	if err != nil {
		rr.mu.Lock()
		delete(rr.running, scope.Root)
		rr.mu.Unlock()
		return
	}
	queue := make(chan int, len(r.Segments))
	for _, i := range r.Pending() {
		queue <- i
	}
	close(queue)
	workers := replayWorkers()
	var group sync.WaitGroup
	for w := 0; w < workers; w++ {
		group.Add(1)
		rr.wg.Add(1)
		go func() {
			defer rr.wg.Done()
			defer group.Done()
			rr.work(ws, queue)
		}()
	}
	rr.wg.Add(1)
	go func() {
		defer rr.wg.Done()
		group.Wait()
		rr.mu.Lock()
		delete(rr.running, scope.Root)
		rr.mu.Unlock()
		if r := staging.Replay(scope.Root); r == nil {
			log.Printf("shmem: history replay for %s finished", scope.User)
		}
	}()
}

// work takes segments off queue and runs each to its end.
func (rr *replayRunner) work(ws sharingWorkspace, queue <-chan int) {
	defer func() {
		if r := recover(); r != nil { // never take the server down
			log.Printf("shmem: history replay for %s panicked: %v", ws.Pub.ActorUser, r)
		}
	}()
	l := rr.newLLM()
	for seg := range queue {
		failures := 0
		for {
			res, err := rr.scan(ws, l, seg)
			if err != nil {
				failures++
				log.Printf("shmem: history replay for %s, segment %d: %v", ws.Pub.ActorUser, seg, err)
				if failures >= replayMaxFailures {
					return // the segment keeps its cursor for the next start
				}
				time.Sleep(rr.retry)
				continue
			}
			failures = 0
			// Finished, replaced by a newer replay, or held by another
			// worker: either way, not this worker's to continue.
			if res.Replay == nil || seg >= len(res.Replay.Segments) || res.Replay.Segments[seg].Done {
				break
			}
		}
	}
}
