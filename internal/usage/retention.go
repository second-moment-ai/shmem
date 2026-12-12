package usage

import (
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"
	"time"
)

// RetentionEnv sets how long the store keeps its log rows (activity_log,
// retrievals, hook_runs, sessions): a number of days ("365d", "90d"),
// weeks ("12w") or hours ("48h"), or "forever". Unset (or removed) is
// DefaultLogRetention. Read from the environment, which ~/.shmem/.env
// feeds like every other SHMEM_ setting.
const RetentionEnv = "SHMEM_LOG_RETENTION"

// DefaultLogRetention is the retention when RetentionEnv is unset.
const DefaultLogRetention = 365 * 24 * time.Hour

// ParseRetention reads a retention value. forever reports no pruning; ""
// is the default. An invalid value is an error, and callers fall back to
// the default.
func ParseRetention(s string) (keep time.Duration, forever bool, err error) {
	s = strings.ToLower(strings.TrimSpace(s))
	if s == "" {
		return DefaultLogRetention, false, nil
	}
	if s == "forever" {
		return 0, true, nil
	}
	unit := map[byte]time.Duration{'d': 24 * time.Hour, 'w': 7 * 24 * time.Hour, 'h': time.Hour}[s[len(s)-1]]
	n, perr := strconv.Atoi(s[:len(s)-1])
	if unit == 0 || perr != nil || n <= 0 {
		return DefaultLogRetention, false, fmt.Errorf("%s=%q: want a number of days, weeks or hours (365d, 12w, 48h) or forever", RetentionEnv, s)
	}
	if int64(n) > math.MaxInt64/int64(unit) {
		// Longer than a time.Duration holds (about 292 years): keeping
		// that long is keeping forever, and the product would wrap
		// negative and prune everything.
		return 0, true, nil
	}
	return time.Duration(n) * unit, false, nil
}

// LogRetention is ParseRetention of RetentionEnv. An invalid value keeps
// the default, so a typo never prunes more than the default would.
func LogRetention() (keep time.Duration, forever bool, err error) {
	return ParseRetention(os.Getenv(RetentionEnv))
}

// DescribeRetention is the retention as `shmem config show` prints it.
func DescribeRetention(keep time.Duration, forever bool) string {
	switch {
	case forever:
		return "forever"
	case keep%(24*time.Hour) == 0:
		return strconv.Itoa(int(keep/(24*time.Hour))) + "d"
	}
	return strconv.Itoa(int(keep/time.Hour)) + "h"
}

// LastPrune returns the time of the store's last completed log prune, or
// false when none is recorded.
func LastPrune(x DBTX) (time.Time, bool) {
	var v string
	if err := x.QueryRow(`SELECT value FROM log_meta WHERE key = ?`, lastPruneKey).Scan(&v); err != nil {
		return time.Time{}, false
	}
	ms, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return time.Time{}, false
	}
	return time.UnixMilli(ms), true
}

// SetLastPrune records a completed prune at t.
func SetLastPrune(x DBTX, t time.Time) error {
	_, err := x.Exec(`INSERT INTO log_meta(key, value) VALUES(?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`, lastPruneKey, strconv.FormatInt(t.UnixMilli(), 10))
	return err
}
