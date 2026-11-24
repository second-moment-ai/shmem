package staging

import (
	"strings"
	"sync"
	"time"

	"github.com/second-moment-ai/shmem/internal/sharing"
)

// Audience is a share target and, when the server could say, who reads
// it. A never-rule about a person ("feedback about someone must not
// reach them") can only be judged knowing whether that person reads the
// target; Readers lets the share check tell.
type Audience struct {
	Target  string
	Readers []string // nil: unknown
}

// readersTTL bounds how long a target's readers are reused. Grants
// change rarely, and one scan checks many nominations against the same
// few targets; an unreachable server is not asked again for each.
const readersTTL = 10 * time.Minute

type readersEntry struct {
	readers []string
	at      time.Time
}

var readersCache = struct {
	sync.Mutex
	m map[string]readersEntry
}{m: map[string]readersEntry{}}

// audienceFor is target with its readers, looked up through pub's
// roster (see sharing.Publisher.Roster) and cached per account and
// target. A lookup that fails leaves Readers nil.
func audienceFor(pub sharing.Publisher, target string) Audience {
	if target == "" || pub.Root == "" {
		// No account to look the target up for.
		return Audience{Target: target}
	}
	key := pub.Root + "\x00" + target
	readersCache.Lock()
	e, ok := readersCache.m[key]
	readersCache.Unlock()
	if !ok || time.Since(e.at) > readersTTL {
		roster := pub.Roster()
		readers, found := roster.Readers(target)
		roster.Close()
		if !found {
			readers = nil
		}
		e = readersEntry{readers: readers, at: time.Now()}
		readersCache.Lock()
		readersCache.m[key] = e
		readersCache.Unlock()
	}
	return Audience{Target: target, Readers: e.readers}
}

// readersLine tells the share check who reads the target, when known.
func (a Audience) readersLine() string {
	if a.Readers == nil {
		return ""
	}
	seen := map[string]bool{}
	var names []string
	for _, r := range a.Readers {
		if r != "" && !seen[r] {
			seen[r] = true
			names = append(names, r)
		}
	}
	if len(names) == 0 {
		return ""
	}
	return "\nREADERS (everyone who can read " + a.Target + "): " + strings.Join(names, ", ") +
		"\nA NEVER item about who may see something is judged against these readers.\n"
}
