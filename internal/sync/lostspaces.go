package sync

import (
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/second-moment-ai/shmem/internal/remotes"
)

// lostSpaceWindow is how long `shmem admin status` and get_stats keep
// mentioning a space the sweep dropped.
const lostSpaceWindow = 30 * 24 * time.Hour

// LostSpaceNotice returns a notice naming the spaces the sweep dropped
// in the last 30 days because they are no longer shared with this
// account, and how many facts each took with it. Empty when there are
// none or no remote is configured. Reads the default remote's sync
// state without dialing.
func LostSpaceNotice(now time.Time) string {
	store, err := remotes.Load()
	if err != nil {
		return ""
	}
	r, ok := store.DefaultRemote()
	if !ok {
		return ""
	}
	root, ok := hostedRoot()
	if !ok {
		return ""
	}
	state, err := LoadState(filepath.Join(root, ".sync"), r.URL)
	if err != nil {
		return ""
	}
	return formatLostSpaces(state.LostSpacesSince(now.Add(-lostSpaceWindow)))
}

func formatLostSpaces(lost []LostSpace) string {
	if len(lost) == 0 {
		return ""
	}
	lines := make([]string, 0, len(lost))
	for _, ls := range lost {
		lines = append(lines, fmt.Sprintf("Notice: %s is no longer shared with you; sync removed %d of its %s from this store on %s.",
			ls.Space, ls.Removed, pluralFacts(ls.Removed), ls.At.Local().Format(time.DateOnly)))
	}
	return strings.Join(lines, "\n")
}
