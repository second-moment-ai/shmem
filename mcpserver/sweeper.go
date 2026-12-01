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

// Server sweeps: the background share scan for accounts on a server
// (not internal/sync's shared-project sweep). An MCP-only
// client has no Stop hook to run it, and a client that pushes to the
// server leaves the scanning to it, so the server scans for every
// account that has turned sharing on. A write marks the account dirty;
// a worker scans it once the same gate the local scan uses
// (staging.ScanDue: cooldown, enough new facts) says it's due, or once
// it has waited sweepBackstop with fewer facts than the minimum. Scans
// run on a bounded pool, one per account at a time (staging.Scan also
// takes the account root's scan lock), on the scan LLM
// (SHMEM_SCAN_*, inheriting the QA model).

const (
	sweepTick     = time.Minute
	sweepBackstop = time.Hour
	sweepRetry    = 15 * time.Minute // after a failed sweep
)

// sweepAccount is one account waiting for a sweep.
type sweepAccount struct {
	scope   RequestScope
	since   time.Time // first write not yet swept
	last    time.Time // latest write
	running bool
	retryAt time.Time // after a failed sweep, not before this
}

type sweeper struct {
	mu       sync.Mutex
	accounts map[string]*sweepAccount // by account root
	slots    chan struct{}
	start    sync.Once
	wg       sync.WaitGroup // running sweeps, for tests
	// newLLM and scan are swapped in tests.
	newLLM func() llm.LLM
	scan   func(sharingWorkspace, llm.LLM) (staging.ScanResult, error)
}

var sweeps = newSweeper()

func newSweeper() *sweeper {
	return &sweeper{
		accounts: map[string]*sweepAccount{},
		slots:    make(chan struct{}, sweepWorkers()),
		newLLM: func() llm.LLM {
			if l, err := llm.NewScanLLMFromEnv(); err == nil {
				return l
			}
			return GetLLM()
		},
		scan: func(ws sharingWorkspace, l llm.LLM) (staging.ScanResult, error) {
			return staging.ScanWith(ws.Pub, l, time.Time{}, "")
		},
	}
}

// sweepWorkers is how many sweeps may run at once: SHMEM_SCAN_WORKERS,
// default 2.
func sweepWorkers() int {
	if n, err := strconv.Atoi(os.Getenv("SHMEM_SCAN_WORKERS")); err == nil && n > 0 {
		return n
	}
	return 2
}

// sweepsOff reports whether this server runs no sweeps: sharing not
// offered, or the ambient scan switched off.
func sweepsOff() bool {
	return staging.SharingDisabled() || os.Getenv("SHMEM_SCAN") == "off"
}

// markDirty records a write to an account's own root.
func (s *sweeper) markDirty(scope RequestScope) {
	if scope.User == "" || scope.CrossUser || sweepsOff() {
		return
	}
	root := scope.Root
	if root == "" || !staging.AccountSharingEnabled(root) {
		return
	}
	now := time.Now()
	s.mu.Lock()
	a, ok := s.accounts[root]
	if !ok {
		a = &sweepAccount{scope: RequestScope{Root: root, User: scope.User}, since: now}
		s.accounts[root] = a
	}
	a.last = now
	s.mu.Unlock()
	s.start.Do(func() { go s.loop() })
	// A replay a restart interrupted resumes with the account's next
	// write.
	replays.ensure(RequestScope{Root: root, User: scope.User})
}

func (s *sweeper) loop() {
	t := time.NewTicker(sweepTick)
	defer t.Stop()
	for range t.C {
		s.tick(time.Now())
	}
}

// tick starts every sweep that is due.
func (s *sweeper) tick(now time.Time) {
	type candidate struct {
		a           *sweepAccount
		since, last time.Time
	}

	s.mu.Lock()
	var due []candidate
	for root, a := range s.accounts {
		if a.running || now.Before(a.retryAt) {
			continue
		}
		if sweepsOff() || !staging.AccountSharingEnabled(root) {
			delete(s.accounts, root)
			continue
		}
		due = append(due, candidate{a, a.since, a.last})
	}
	s.mu.Unlock()

	for _, c := range due {
		a := c.a
		flush := now.Sub(c.since) >= sweepBackstop
		ws, err := accountWorkspace(a.scope, "shmem-sweep")
		if err != nil {
			continue
		}
		if !staging.ScanDue(ws.Root(), ws.DBPath(), ws.Pub.ActorUser, flush) {
			if flush && !staging.InCooldown(ws.Root()) {
				// Waited the backstop, out of the cooldown, and still
				// nothing to scan: the writes were nothing the scan reads
				// (replicas, events).
				s.forget(a, c.last)
			}
			continue
		}
		select {
		case s.slots <- struct{}{}:
		default:
			return // pool busy: the rest wait for the next tick
		}
		s.mu.Lock()
		a.running = true
		started := a.last
		s.mu.Unlock()
		s.wg.Add(1)
		go s.sweep(a, ws, started)
	}
}

// sweep runs one account's scan.
func (s *sweeper) sweep(a *sweepAccount, ws sharingWorkspace, started time.Time) {
	defer s.wg.Done()
	defer func() { <-s.slots }()
	defer func() {
		if r := recover(); r != nil { // never take the server down
			log.Printf("shmem: background share scan for %s panicked: %v", a.scope.User, r)
		}
		s.mu.Lock()
		a.running = false
		s.mu.Unlock()
	}()
	res, err := s.scan(ws, s.newLLM())
	if err != nil {
		// Retry later, not every tick: a failing provider would
		// otherwise be called once a minute. The scan state is left as
		// it was, so nothing is skipped.
		s.mu.Lock()
		a.retryAt = time.Now().Add(sweepRetry)
		s.mu.Unlock()
		log.Printf("shmem: background share scan for %s: %v", a.scope.User, err)
		return
	}
	if !res.Empty() || res.Evaluated > 0 {
		log.Printf("shmem: background share scan for %s: %d evaluated, %d nominated, %d auto-shared",
			a.scope.User, res.Evaluated, len(res.Nominations), len(res.AutoShared))
	}
	if staging.Backlog(ws.Root()) {
		// More is waiting, whichever scan left it (this one, or a
		// manual one that held the lock): the next tick scans it.
		return
	}
	s.forget(a, started)
}

// forget drops an account swept up to its write at upTo, unless it has
// been written to since.
func (s *sweeper) forget(a *sweepAccount, upTo time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if a.last.After(upTo) {
		a.since = a.last
		return
	}
	if s.accounts[a.scope.Root] == a {
		delete(s.accounts, a.scope.Root)
	}
}

// busy reports whether a sweep of the account at root is running.
func (s *sweeper) busy(root string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.accounts[root]
	return ok && a.running
}

// manualScanInterval is how often an account on a server may ask for a
// scan with scan_shares. The cooldown doesn't apply to an asked-for scan,
// but each one is an LLM call on the server's bill.
const manualScanInterval = time.Minute
