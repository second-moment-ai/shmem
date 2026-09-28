package staging

import (
	"errors"
	"os"
	"strconv"
	"time"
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

// ErrSharingDisabled is returned by sharing surfaces when sharing has
// not been enabled (or was explicitly switched off).
var ErrSharingDisabled = errors.New("sharing is off on this machine (set SHMEM_SHARING=on in ~/.shmem/.env to enable it)")

// SharingDisabled reports whether sharing is off. Off is the default;
// only an explicit SHMEM_SHARING=on (or 1/true) enables it.
func SharingDisabled() bool {
	switch os.Getenv("SHMEM_SHARING") {
	case "on", "1", "true":
		return false
	}
	return true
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

	last := LastEval(root)
	cooldown := scanDefaultCooldown
	if v := os.Getenv("SHMEM_SCAN_COOLDOWN"); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			cooldown = d
		}
	}
	if !last.IsZero() && time.Since(last) < cooldown {
		return false
	}

	minFacts := scanDefaultMinFacts
	if v := os.Getenv("SHMEM_SCAN_MIN_FACTS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			minFacts = n
		}
	}
	since := last
	if since.IsZero() {
		since = time.Now().Add(-4 * time.Hour)
	}
	// Probe the same window the scan evaluates, not just minFacts of raw
	// rows: GatherFacts drops derived kinds (share-events, distilled
	// outputs) and foreign replicas, so capping the fetch at minFacts
	// would let a handful of filtered rows in the earliest-N window push
	// the qualifying count below the threshold and suppress the scan even
	// when plenty of new facts exist just past the cap.
	facts, err := GatherFacts(dbPath, since, scanWindow, "", selfUser)
	return err == nil && len(facts) >= minFacts
}
