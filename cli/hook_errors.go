package cli

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// hookErrorsFile, in the shmem root, is where a capture integration with no
// visible error channel of its own records failures, so `shmem admin status`
// can show them. The OpenCode plugin writes it: OpenCode 2.x gives plugins
// no log or toast, and a hook that throws blocks the user's prompt. Each
// line is an RFC 3339 time, a tab, the agent, a tab, and the message.
const hookErrorsFile = "hook-errors.log"

// hookFailuresWindow is how far back status looks for capture failures.
const hookFailuresWindow = 7 * 24 * time.Hour

// hookFailuresLine summarizes the capture failures recorded in root since
// now-hookFailuresWindow, or returns "" when there are none.
func hookFailuresLine(root string, now time.Time) string {
	f, err := os.Open(filepath.Join(root, hookErrorsFile))
	if err != nil {
		return ""
	}
	defer f.Close()

	since := now.Add(-hookFailuresWindow)
	n := 0
	var lastWhen time.Time
	var lastAgent, lastMsg string
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		parts := strings.SplitN(sc.Text(), "\t", 3)
		if len(parts) != 3 {
			continue
		}
		when, err := time.Parse(time.RFC3339Nano, parts[0])
		if err != nil || when.Before(since) {
			continue
		}
		n++
		if !when.Before(lastWhen) {
			lastWhen, lastAgent, lastMsg = when, parts[1], parts[2]
		}
	}
	if n == 0 {
		return ""
	}
	times := "time"
	if n != 1 {
		times = "times"
	}
	return fmt.Sprintf("%s capture failed %d %s in the last 7 days; last %s: %s",
		lastAgent, n, times, lastWhen.Local().Format("2006-01-02 15:04"), lastMsg)
}
