package staging

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/second-moment-ai/shmem/internal/config"
)

// Sharing gates. Sharing is OFF BY DEFAULT (opt-in): every sharing
// surface (CLI verbs, agent tools, ambient scans, notices) refuses
// until the user sets SHMEM_SHARING=on. Existing capture-only users see
// no new UX until they opt in; a proper upgrade/onboarding flow may
// revisit this default. Two switches:
//
//   - SHMEM_SHARING=on enables sharing. Once on, the ambient machinery
//     (session-end scan, in-conversation delta, background scan,
//     tool-result notices) runs without further setup.
//   - SHMEM_SCAN=off silences just the ambient scan and its notices,
//     leaving the explicit verbs working.
//
// Even with sharing on, nothing shares without an explicit act or a
// share-mode rule the user wrote — the pipeline NOMINATES, it never
// publishes on its own.

// ErrNominationNotFound is returned (wrapped) for a nomination id that
// names no nomination.
var ErrNominationNotFound = errors.New("not found")

// ErrNotStaged is returned (wrapped) when a nomination is acted on that
// is no longer staged: already shared, discarded, or forgotten.
var ErrNotStaged = errors.New("no longer staged")

// ErrInvalidRequest is matched (errors.Is) by a request staging refuses
// as malformed or contradictory.
var ErrInvalidRequest = errors.New("invalid request")

// ErrAlreadyNominated is matched when the same facts are already
// nominated for a target.
var ErrAlreadyNominated = errors.New("already nominated")

// marked is an error whose message stands as written and which
// errors.Is matches to a sentinel, so a caller can classify it without
// the message changing.
type marked struct {
	msg string
	is  error
}

func (e marked) Error() string        { return e.msg }
func (e marked) Is(target error) bool { return target == e.is }

// mark returns a marked error: format's message, matching is.
func mark(is error, format string, args ...any) error {
	return marked{msg: fmt.Sprintf(format, args...), is: is}
}

// ErrNoServer is returned by sharing surfaces with no shmem server to
// share through: sharing is how what you share reaches anyone else, so
// it needs one.
var ErrNoServer = errors.New("sharing needs a shmem server, which is how what you share reaches anyone else; sign in to one with: shmem login")

// ErrSharingDisabled is returned by sharing surfaces when sharing has
// not been enabled (or was explicitly switched off). Its message names
// the env file of the active root, read when the message is asked for:
// a package-level value is built before the root is settled.
var ErrSharingDisabled error = sharingDisabledError{}

type sharingDisabledError struct{}

func (sharingDisabledError) Error() string {
	return "sharing is off on this machine (set SHMEM_SHARING=on in " + config.EnvFileLabel() + " to enable it)"
}

// SharingDisabled reports whether sharing is off. Off is the default;
// only an explicit SHMEM_SHARING=on (or 1/true) enables it.
func SharingDisabled() bool {
	switch os.Getenv("SHMEM_SHARING") {
	case "on", "1", "true":
		return false
	}
	return true
}

// Accounts on a server opt in one by one. SHMEM_SHARING on the server
// process is the operator's switch (this server offers sharing); each
// account then turns sharing on for itself, recorded in its root, since
// an MCP-only user has no environment of their own to set. An operator
// who decides for its users up front (an app embedding shmem) sets
// SHMEM_ACCOUNT_SHARING=on as well, and an account that has never chosen
// starts with sharing on; turning it off still holds.

// ErrAccountSharingOff is returned by the server's sharing tools for an
// account that hasn't opted in.
var ErrAccountSharingOff = errors.New("sharing is off for your account on this server; turn it on with the set_sharing tool (enabled: true)")

// accountSharing is the per-account setting, <root>/sharing.json.
type accountSharing struct {
	Enabled bool      `json:"enabled"`
	Changed time.Time `json:"changed"`
	// Previous is the setting this one replaced, nil when the account
	// had none, so the record alone says what it was before.
	Previous        *bool     `json:"previous,omitempty"`
	PreviousChanged time.Time `json:"previous_changed,omitzero"`
}

func accountSharingPath(root string) string { return filepath.Join(root, "sharing.json") }

// AccountSharingEnabled reports whether the account whose root this is
// has turned sharing on.
func AccountSharingEnabled(root string) bool {
	enabled, _ := AccountSharing(root)
	return enabled
}

// AccountSharing reports the account's sharing setting, and whether it
// has ever set one. An account that hasn't has the operator's default
// (accountSharingDefault). A file that exists but can't be read or
// parsed counts as set and off, so nothing takes it for unset and
// overwrites an opt-out.
func AccountSharing(root string) (enabled, set bool) {
	data, ok, err := readState(root, sharingState)
	if err == nil && !ok {
		return accountSharingDefault(), false
	}
	if err != nil {
		logUnreadableSharing(root, err)
		return false, true
	}
	var s accountSharing
	if err := json.Unmarshal(data, &s); err != nil {
		logUnreadableSharing(root, err)
		return false, true
	}
	return s.Enabled, true
}

// unreadableSharingLogged holds the roots whose unreadable sharing.json
// has been logged, so a file read on every tick is logged once.
var unreadableSharingLogged sync.Map

// logUnreadableSharing records a sharing.json that counts as off only
// because it can't be read or parsed.
func logUnreadableSharing(root string, err error) {
	if _, seen := unreadableSharingLogged.LoadOrStore(root, true); !seen {
		log.Printf("shmem: %s is unreadable, so sharing counts as off for that account: %v", accountSharingPath(root), err)
	}
}

// accountSharingDefault is the setting of an account that has never
// chosen: on only with SHMEM_ACCOUNT_SHARING=on (or 1/true).
func accountSharingDefault() bool {
	switch os.Getenv("SHMEM_ACCOUNT_SHARING") {
	case "on", "1", "true":
		return true
	}
	return false
}

// SetAccountSharing records an account's sharing setting in its root.
func SetAccountSharing(root string, enabled bool) error {
	next := accountSharing{Enabled: enabled, Changed: time.Now().UTC()}
	if data, ok, err := readState(root, sharingState); err == nil && ok {
		var prev accountSharing
		if json.Unmarshal(data, &prev) == nil {
			next.Previous, next.PreviousChanged = &prev.Enabled, prev.Changed
		}
	}
	data, _ := json.Marshal(next)
	return writeState(root, sharingState, data)
}

// InCooldown reports whether the last scan of the workspace at root is
// more recent than the cooldown (SHMEM_SCAN_COOLDOWN, default 30m).
func InCooldown(root string) bool {
	cooldown := scanDefaultCooldown
	if v := os.Getenv("SHMEM_SCAN_COOLDOWN"); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			cooldown = d
		}
	}
	st := loadScanState(root)
	if st.Backlog {
		return false // a backlog is worked through without pause
	}
	return !st.LastEval.IsZero() && time.Since(st.LastEval) < cooldown
}

// Ambient scan tunables.
const (
	scanDefaultMinFacts = 15
	scanDefaultCooldown = 30 * time.Minute
)

// ShouldScan is the ONE ambient-scan gate every surface shares (the
// Stop hook and the MCP background scan): sharing not disabled, scan
// not disabled, cooldown elapsed, and enough new capture-plane facts to
// be worth an LLM call. The first scan seeds the rules file (via
// EnsureRulesFile inside Scan), so SHMEM_SHARING=on is the only
// activation step — no rules setup needed before the scan can run.
func ShouldScan(root, dbPath, selfUser string) bool {
	if SharingDisabled() {
		return false
	}
	if os.Getenv("SHMEM_SCAN") == "off" {
		return false
	}

	return ScanDue(root, dbPath, selfUser, false)
}

// ScanDue is ShouldScan's cooldown and new-facts test without the
// switches: the cooldown has elapsed and the window holds enough new
// capture-plane facts. flush waives the minimum, for a window that has
// waited long enough: any new fact makes it due.
func ScanDue(root, dbPath, selfUser string, flush bool) bool {
	if InCooldown(root) {
		return false
	}
	if loadScanState(root).Backlog {
		// Due even when the next window holds none of this user's
		// facts: the scan moves the cursor past it.
		return true
	}

	minFacts := scanDefaultMinFacts
	if v := os.Getenv("SHMEM_SCAN_MIN_FACTS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			minFacts = n
		}
	}
	// Probe the same window the scan evaluates, not just minFacts of raw
	// rows: the window drops derived kinds (share-events, distilled
	// outputs) and foreign replicas, so capping the fetch at minFacts
	// would let a handful of filtered rows in the earliest-N window push
	// the qualifying count below the threshold and suppress the scan even
	// when plenty of new facts exist just past the cap.
	facts, next, err := gatherWindow(root, dbPath, scanWindow, "", selfUser)
	if err != nil {
		return false
	}
	// A full window is due whatever it holds: more is waiting past it,
	// and only a scan moves the cursor. Without this, a window of nothing
	// but derived rows (a share burst's stand-ins and share events) is
	// never due, and the account's own facts behind it are never scanned.
	if next.Backlog {
		return true
	}
	if len(facts) == 0 {
		return false
	}
	return flush || len(facts) >= minFacts
}
