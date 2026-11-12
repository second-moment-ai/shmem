package sync

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/second-moment-ai/shmem/internal/remotes"
	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/types"
	"github.com/second-moment-ai/shmem/internal/warn"
)

// A machine's first pull reads only the account's last 30 days, so ask
// works within seconds of signing in. The rest of the account's history
// then downloads in the background: a detached process walks the
// account from the beginning up to where that first pull started,
// inserting what this machine doesn't have. Its progress lives in
// .sync/history.json, which `shmem status` reads, and a download cut
// short resumes from its cursor on the next login or pull.
//
// The download is single-instance (history.lock, held for the whole
// run, across processes on every platform) and shares the store with
// every other sync: each page is inserted under the sync lock, so a
// pull or hook writing the same facts at the same moment never races
// its dedup checks.
//
// The server pages facts by whole seconds, strictly after the cursor,
// so a page that ends partway through a second would lose the rest of
// that second. Each page therefore asks again from the start of the
// last second it reached, the id and dedup-key checks drop what is
// already here, and a page filled by a single second grows until the
// second fits.

const (
	historyFileName = "history.json"
	historyLockName = "history.lock"

	// CatchUpWindow is how far back a machine's first pull reads. The
	// history download covers everything before it.
	CatchUpWindow = 30 * 24 * time.Hour

	// historyRetryAfter spaces out automatic resumes of a download that
	// failed, so a remote that keeps failing isn't retried on every
	// background pull. An explicit resume (login, `shmem pull`) ignores it.
	historyRetryAfter = 10 * time.Minute
)

// historyPageSize is the download's page size; a variable for tests.
// historyMaxPageSize is the most the server returns in one page, the
// ceiling a page grows to when one second holds more facts than fit.
var (
	historyPageSize    = 500
	historyMaxPageSize = 5000
)

// History download states, as stored in history.json.
const (
	HistoryPending     = "pending"     // requested, not started yet
	HistoryDownloading = "downloading" // a download has started
	HistoryFailed      = "failed"      // the last attempt stopped on an error
	HistoryComplete    = "complete"
)

// ErrHistoryBusy reports that another process is running the download.
var ErrHistoryBusy = errors.New("sync: the history download is already running")

// errHistorySuperseded stops a download whose record was replaced
// while it ran (the machine switched accounts): the new record is the
// new account's, and this download must not write over it.
var errHistorySuperseded = errors.New("sync: history: the download was superseded by a new sign-in")

// History is the persisted progress of the full-history download for
// one account on one remote.
type History struct {
	RemoteURL string `json:"remote_url"`
	Account   string `json:"account,omitempty"`
	Status    string `json:"status"`
	// Until is where the download stops: facts after it come through
	// the regular pull. Fixed when the download first starts.
	Until time.Time `json:"until,omitempty"`
	// Cursor is the timestamp of the last fact downloaded; a resumed
	// download asks again from the start of its second.
	Cursor time.Time `json:"cursor,omitempty"`
	// Downloaded counts memories this download added to the store.
	Downloaded int       `json:"downloaded"`
	Error      string    `json:"error,omitempty"`
	UpdatedAt  time.Time `json:"updated_at,omitempty"`

	path string
}

// historyPaths resolves the sync-state dir and remote URL for the named
// remote ("" = default) without dialing.
func historyPaths(remoteName string) (dir, url string, ok bool) {
	st, err := remotes.Load()
	if err != nil {
		return "", "", false
	}
	r, found := st.Get(remoteName)
	if !found {
		return "", "", false
	}
	root, found := hostedRoot()
	if !found {
		return "", "", false
	}
	return filepath.Join(root, ".sync"), r.URL, true
}

// loadHistory reads dir's history.json. A missing or unreadable file,
// or one for another remote, returns nil.
func loadHistory(dir, url string) *History {
	data, err := os.ReadFile(filepath.Join(dir, historyFileName))
	if err != nil {
		return nil
	}
	var h History
	if json.Unmarshal(data, &h) != nil || h.RemoteURL != url {
		return nil
	}
	h.path = filepath.Join(dir, historyFileName)
	return &h
}

// save writes the history atomically (temp file + rename), so status
// never reads a torn file.
func (h *History) save() error {
	h.UpdatedAt = time.Now()
	data, err := json.MarshalIndent(h, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(h.path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".history-*.json")
	if err != nil {
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	if err := os.Rename(tmp.Name(), h.path); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	return nil
}

// newHistory starts a fresh, pending download record.
func newHistory(dir, url, account string) *History {
	return &History{
		RemoteURL: url,
		Account:   account,
		Status:    HistoryPending,
		path:      filepath.Join(dir, historyFileName),
	}
}

// resetHistory records a fresh pending download for account, replacing
// any earlier one. Called when the sync state starts over.
func resetHistory(dir, url, account string) error {
	return newHistory(dir, url, account).save()
}

// historyRunning reports whether a process holds the download lock.
func historyRunning(dir string) bool {
	release := tryHistoryLock(dir)
	if release == nil {
		return true
	}
	release()
	return false
}

// currentHistory loads the named remote's history record, or nil when
// there is none or it belongs to another account than the one this
// machine is signed in as: a download that was running when the
// machine switched accounts may still have written it.
func currentHistory(remoteName string) (dir string, h *History) {
	dir, url, ok := historyPaths(remoteName)
	if !ok {
		return "", nil
	}
	h = loadHistory(dir, url)
	if h == nil {
		return dir, nil
	}
	if account := CachedAccount(remoteName); account != "" && h.Account != "" && h.Account != account {
		return dir, nil
	}
	return dir, h
}

// superseded reports whether the record on disk is no longer this
// one's: another account's, or gone.
func (h *History) superseded() bool {
	cur := loadHistory(filepath.Dir(h.path), h.RemoteURL)
	return cur == nil || cur.Account != h.Account
}

// RequestHistoryDownload records that the named remote's account
// history should be downloaded, keeping the progress of a download
// already under way for the same account. Reports whether a download
// is needed (false once it is complete). Never dials.
func RequestHistoryDownload(remoteName string) (bool, error) {
	dir, url, ok := historyPaths(remoteName)
	if !ok {
		return false, fmt.Errorf("sync: no remote %q configured", remoteName)
	}
	account := CachedAccount(remoteName)
	h := loadHistory(dir, url)
	switch {
	case h == nil, account != "" && h.Account != "" && h.Account != account:
		return true, resetHistory(dir, url, account)
	case h.Status == HistoryComplete:
		return false, nil
	}
	return true, nil
}

// HistoryNeedsResume reports whether a history download for the named
// remote was requested, is unfinished, and is not running now. With
// auto set (a background pull deciding on its own), a download that
// failed recently is left alone until historyRetryAfter has passed.
// Never dials; a remote with no history record never needs one.
func HistoryNeedsResume(remoteName string, auto bool) bool {
	dir, h := currentHistory(remoteName)
	if h == nil || h.Status == HistoryComplete {
		return false
	}
	if historyRunning(dir) {
		return false
	}
	if auto && h.Status == HistoryFailed && time.Since(h.UpdatedAt) < historyRetryAfter {
		return false
	}
	return true
}

// HistoryStatusLine is the one line `shmem status` shows about the
// history download: progress while it runs, a retry hint when it
// stopped, that it finished for a week after it does (so whoever asks
// right after sign-in can tell it is done), and "" otherwise.
func HistoryStatusLine(remoteName string) string {
	dir, h := currentHistory(remoteName)
	if h == nil {
		return ""
	}
	if h.Status == HistoryComplete {
		if time.Since(h.UpdatedAt) > historyDoneShown {
			return ""
		}
		return "older memories: all downloaded"
	}
	return h.statusLine(historyRunning(dir))
}

// historyDoneShown is how long status keeps saying the download finished.
const historyDoneShown = 7 * 24 * time.Hour

// statusLine counts only what the download itself added. The regular
// pull can bring older memories too (it fetches the facts behind every
// project membership, whatever their age), so a download may add few
// or none; then the line shows no count rather than "0 so far".
func (h *History) statusLine(running bool) string {
	soFar := ""
	if h.Downloaded > 0 {
		soFar = fmt.Sprintf(" (%s so far)", FormatCount(h.Downloaded))
	}
	switch {
	case running:
		return "older memories: downloading" + soFar
	case h.Status == HistoryPending:
		return "older memories: not downloaded yet. shmem pull starts it"
	default:
		// Failed, or a download whose process ended without finishing
		// (the machine slept, the process was killed).
		return "older memories: download stopped" + soFar + ". shmem pull resumes it"
	}
}

// HistoryProgress is reported after each page of DownloadHistory.
type HistoryProgress struct {
	Fetched    int // facts the server returned this page
	Downloaded int // facts added to the store so far, across runs
	Cursor     time.Time
}

// DownloadHistory downloads the account's history older than the
// regular pull's reach, resuming a download cut short. Returns
// ErrHistoryBusy when another process is running it, and nil at once
// when it is already complete. A failure, including an unreachable or
// refusing remote, is recorded for status and backoff, and the next
// resume continues from the last page that landed.
func (s *SyncedMemoryDB) DownloadHistory(ctx context.Context, onPage func(HistoryProgress)) (err error) {
	dir := s.stateDir()
	if dir == "" {
		return fmt.Errorf("sync: history: no sync-state dir")
	}
	release := tryHistoryLock(dir)
	if release == nil {
		return ErrHistoryBusy
	}
	defer release()
	if s.remote == nil {
		err := ErrNoRemote
		if s.refused != nil {
			err = fmt.Errorf("sync: history: %w", s.refused)
		}
		s.recordHistoryFailure(dir, err)
		return err
	}

	s.mu.Lock()
	url := s.state.RemoteURL
	lastSync := s.state.LastSync
	s.mu.Unlock()
	account := s.account

	h := loadHistory(dir, url)
	if h == nil || (account != "" && h.Account != "" && h.Account != account) {
		h = newHistory(dir, url, account)
	}
	if h.Status == HistoryComplete {
		return nil
	}
	if h.Account == "" {
		h.Account = account
	}
	if h.Until.IsZero() {
		h.Until = historyBoundary(lastSync, time.Now())
	}
	h.Status = HistoryDownloading
	h.Error = ""
	if serr := h.save(); serr != nil {
		return fmt.Errorf("sync: history: %w", serr)
	}
	defer func() {
		if err != nil && !errors.Is(err, errHistorySuperseded) {
			h.Status = HistoryFailed
			h.Error = err.Error()
			_ = h.save()
		}
	}()

	pageSize := historyPageSize
	for {
		if cerr := ctx.Err(); cerr != nil {
			return fmt.Errorf("sync: history: %w", cerr)
		}
		if h.superseded() {
			return errHistorySuperseded
		}
		since := historySince(h.Cursor)
		facts, hasMore, ferr := s.remote.ListFactsSince(ctx, since, pageSize, "")
		if ferr != nil {
			return fmt.Errorf("sync: history: %w", ferr)
		}
		// Facts after the boundary are the regular pull's.
		inRange := facts[:0:0]
		for _, f := range facts {
			if !f.Timestamp.After(h.Until) {
				inRange = append(inRange, f)
			}
		}
		imported, ierr := s.insertHistoryPage(ctx, inRange)
		if ierr != nil {
			return ierr
		}
		reachedEnd := !hasMore || len(facts) == 0 || len(inRange) < len(facts)
		stuck := false
		if len(inRange) > 0 {
			last := inRange[len(inRange)-1].Timestamp
			// A full page that never left the second it started in
			// would ask for that same second again, forever.
			stuck = !reachedEnd && !historySince(last).After(since)
			if stuck && pageSize < historyMaxPageSize {
				pageSize = min(pageSize*2, historyMaxPageSize)
			} else if stuck {
				// More facts share one second than the server returns
				// in a page; step past it rather than stop for good.
				warn.Warnf("sync", "history download: more than %d memories share the second %s; some of them may be missing", historyMaxPageSize, last.UTC().Format(time.RFC3339))
				last = last.Truncate(time.Second).Add(time.Second)
				stuck = false
			}
			if !stuck {
				h.Cursor = last
			}
		}
		h.Downloaded += imported
		if reachedEnd {
			h.Status = HistoryComplete
		}
		if h.superseded() {
			return errHistorySuperseded
		}
		if serr := h.save(); serr != nil {
			warn.Warnf("sync", "saving history download progress: %v", serr)
		}
		if onPage != nil {
			onPage(HistoryProgress{Fetched: len(facts), Downloaded: h.Downloaded, Cursor: h.Cursor})
		}
		if reachedEnd {
			return nil
		}
	}
}

// historySince is the request cursor that re-reads cursor's whole
// second: the server returns facts in a later second than the one it
// is given. A download that hasn't started asks from the beginning.
func historySince(cursor time.Time) time.Time {
	if cursor.IsZero() {
		return time.Unix(0, 0)
	}
	return cursor.Truncate(time.Second).Add(-time.Second)
}

// recordHistoryFailure marks a requested, unfinished download for this
// account as failed with err, so status says it stopped and background
// pulls back off. Called with the download lock held.
func (s *SyncedMemoryDB) recordHistoryFailure(dir string, err error) {
	s.mu.Lock()
	url := s.state.RemoteURL
	s.mu.Unlock()
	h := loadHistory(dir, url)
	if h == nil || h.Status == HistoryComplete {
		return
	}
	if s.account != "" && h.Account != "" && h.Account != s.account {
		return
	}
	h.Status = HistoryFailed
	h.Error = err.Error()
	_ = h.save()
}

// historyBoundary is where the download stops. When the regular pull
// has run, it reaches back at least CatchUpWindow from now: its first
// window started that far before a moment no later than now. Before
// any pull has landed a fact, the next one's window starts later than
// any boundary chosen now, so the download runs up to now.
func historyBoundary(lastSync, now time.Time) time.Time {
	if lastSync.IsZero() {
		return now
	}
	return now.Add(-CatchUpWindow)
}

// insertHistoryPage stores one page under the sync lock, deduplicating
// by fact id and dedup key as the regular pull does. Returns how many
// facts it added.
func (s *SyncedMemoryDB) insertHistoryPage(ctx context.Context, facts []types.Fact) (int, error) {
	if len(facts) == 0 {
		return 0, nil
	}
	release, err := s.acquireSyncLock(ctx, true)
	if err != nil {
		return 0, fmt.Errorf("sync: history: %w", err)
	}
	defer release()
	imported := 0
	for _, f := range facts {
		if f.ID != "" {
			if existing, _ := s.local.Store.Get(f.ID); existing != nil {
				continue
			}
		}
		if f.DedupKey != "" {
			if existing, _ := s.local.Store.FindByDedupKey(f.DedupKey); existing != nil {
				continue
			}
		}
		if f.Metadata == nil {
			f.Metadata = map[string]string{}
		}
		f.Metadata[store.ViaKey] = store.ViaPull
		if _, ierr := s.local.InsertFact(f); ierr != nil {
			warn.Warnf("sync", "dropped one remote fact during the history download (insert failed: %v)", ierr)
			continue
		}
		imported++
	}
	ApplyShareEvents(s.local, "", facts)
	return imported, nil
}

// FormatCount renders n with thousands separators (9,412).
func FormatCount(n int) string {
	s := fmt.Sprintf("%d", n)
	neg := strings.HasPrefix(s, "-")
	if neg {
		s = s[1:]
	}
	var b strings.Builder
	for i, c := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(c)
	}
	if neg {
		return "-" + b.String()
	}
	return b.String()
}

// MachineOf returns the machine a fact's caller stamp names: the short
// host after "@" in user@host, "" when there is none. A part with a dot
// is an email's domain (a write through a hosted connector), not a
// machine: capture stamps the short host name.
func MachineOf(callerUser string) string {
	i := strings.LastIndexByte(callerUser, '@')
	if i < 0 || i == len(callerUser)-1 {
		return ""
	}
	host := callerUser[i+1:]
	if strings.Contains(host, ".") {
		return ""
	}
	return host
}

// FactMachine is the machine a fact was written on. A pulled fact's
// caller_user is the account (the server stamps it from the sign-in),
// so the device stamp it was pushed with, kept as its author stamp,
// comes first. "" when neither names a machine.
func FactMachine(f types.Fact) string {
	if m := MachineOf(f.Metadata[store.AuthorStampKey]); m != "" {
		return m
	}
	return MachineOf(f.CallerUser)
}

// machinesOf lists the distinct machines facts were written on, in
// first-seen order.
func machinesOf(facts []types.Fact) []string {
	var out []string
	seen := map[string]bool{}
	for _, f := range facts {
		m := FactMachine(f)
		if m == "" || seen[m] {
			continue
		}
		seen[m] = true
		out = append(out, m)
	}
	return out
}
