package staging

import (
	"strings"
	"sync"
	"time"

	"github.com/second-moment-ai/shmem/internal/permissions"
	"github.com/second-moment-ai/shmem/internal/sharing"
)

// Audience is a share target and, when the server could say, who reads
// it. A never-rule about a person ("feedback about someone must not
// reach them") can only be judged knowing whether that person reads the
// target; Readers lets the share check tell.
type Audience struct {
	Target  string
	Readers []string // nil: unknown
	// Partial marks Readers as only some of them: another account's
	// space lists its owner and the groups this account is in, not the
	// owner's other grants.
	Partial bool
}

// readersTTL bounds how long a target's readers are reused. One scan
// checks many nominations against the same few targets, and an
// unreachable server is not asked again for each; every scan starts
// afresh (forgetReaders), so this only bounds a check outside one.
const readersTTL = 10 * time.Minute

type readersEntry struct {
	readers []string
	at      time.Time
}

var readersCache = struct {
	sync.Mutex
	m map[string]readersEntry
}{m: map[string]readersEntry{}}

// forgetReaders drops root's cached readers, so the next lookup asks
// again.
func forgetReaders(root string) {
	readersCache.Lock()
	defer readersCache.Unlock()
	for k := range readersCache.m {
		if strings.HasPrefix(k, root+"\x00") {
			delete(readersCache.m, k)
		}
	}
}

// audienceFor is target with its readers, looked up through pub's
// roster (see sharing.Publisher.Roster) and cached per account and
// target. A lookup that fails leaves Readers nil.
func audienceFor(pub sharing.Publisher, target string) Audience {
	if target == "" || pub.Root == "" {
		// No account to look the target up for.
		return Audience{Target: target}
	}
	target = pub.OwnTarget(target)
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
	_, _, foreign := permissions.ParseProjectRef(target)
	return Audience{Target: target, Readers: e.readers, Partial: foreign}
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
	if a.Partial {
		return "\nREADERS (some of the people who can read " + a.Target + "; others not listed may read it too): " + strings.Join(names, ", ") +
			"\nA NEVER item about who may see something is judged against these readers, and anyone not listed may be one.\n"
	}
	return "\nREADERS (everyone who can read " + a.Target + "): " + strings.Join(names, ", ") +
		"\nA NEVER item about who may see something is judged against these readers.\n"
}
