// Package push is the prototype of push injection: shmem telling a
// running agent something from memory it did not ask for.
//
// A background check (`shmem hook push-check`, started detached by the
// capture hooks) recalls facts for what the session is doing and asks a
// model whether any of them should interrupt the agent. Notes that pass
// go into a per-session queue file. The next UserPromptSubmit or
// PostToolUse hook takes the queue and hands it to the agent as
// additionalContext. A hook only reads a file; no model runs inside one.
//
// Only three kinds of note are pushed: a constraint the agent is about
// to violate, a decision it is about to reverse, and an assumption that
// memory shows is stale. Related-but-harmless context is never pushed.
// Every delivered note is logged with its id and kind, so the rate at
// which agents act on each kind can be measured and weak kinds cut.
//
// The prototype is off unless SHMEM_PUSH=on.
package push

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"time"
)

// Kind is the reason a note interrupts the agent.
type Kind string

const (
	KindConstraint Kind = "constraint"        // the agent is about to break a stated constraint
	KindReversal   Kind = "reversed_decision" // the agent is about to undo an earlier decision
	KindStale      Kind = "stale_assumption"  // the agent relies on something memory shows has changed

	// KindDigest is not an interrupt: a once-a-session count of what
	// teammates shared since the last digest. It is its own kind so its
	// used rate is measured, and the digest cut, on its own.
	KindDigest Kind = "shares_digest"
)

// Valid reports whether k is an interrupt kind the judge may return.
func (k Kind) Valid() bool {
	switch k {
	case KindConstraint, KindReversal, KindStale:
		return true
	}
	return false
}

// Note is one interrupt waiting for, or delivered to, a session.
type Note struct {
	ID      string    `json:"id"`
	Kind    Kind      `json:"kind"`
	Text    string    `json:"text"`
	FactID  string    `json:"fact_id"`
	Trigger string    `json:"trigger"`
	Created time.Time `json:"created"`
}

// Enabled reports whether the push prototype is switched on.
func Enabled() bool { return os.Getenv("SHMEM_PUSH") == "on" }

// Dir is where push keeps its per-session state under the shmem root.
func Dir(root string) string { return filepath.Join(root, "push") }

var safeSession = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

// sessionPath returns the path of a per-session file, or "" when the
// session id is not safe to use in a file name.
func sessionPath(root, session, ext string) string {
	if !safeSession.MatchString(session) {
		return ""
	}
	return filepath.Join(Dir(root), session+ext)
}

// Enqueue appends notes to the session's queue. The file is replaced by
// a rename, so a hook reading it sees the old queue or the new one.
func Enqueue(root, session string, notes []Note) error {
	if len(notes) == 0 {
		return nil
	}
	p := sessionPath(root, session, ".queue.json")
	if p == "" {
		return fmt.Errorf("push: unusable session id %q", session)
	}
	var q []Note
	if b, err := os.ReadFile(p); err == nil {
		_ = json.Unmarshal(b, &q)
	}
	q = append(q, notes...)
	return writeJSON(p, q)
}

// Take removes and returns the session's queued notes. The queue is
// renamed aside first, so a check enqueueing at the same moment starts a
// fresh queue instead of having its notes deleted unread.
func Take(root, session string) []Note {
	p := sessionPath(root, session, ".queue.json")
	if p == "" {
		return nil
	}
	taken := fmt.Sprintf("%s.taking.%d", p, os.Getpid())
	if err := os.Rename(p, taken); err != nil {
		return nil
	}
	defer os.Remove(taken)
	b, err := os.ReadFile(taken)
	if err != nil {
		return nil
	}
	var q []Note
	if json.Unmarshal(b, &q) != nil {
		return nil
	}
	return q
}

// Delivery is one line of the delivered-notes log, the base of the
// "used" rate: a later pass joins it to what the agent did next.
type Delivery struct {
	Note
	Session   string    `json:"session"`
	Hook      string    `json:"hook"`
	Delivered time.Time `json:"delivered"`
}

// LogDelivered appends the notes a hook handed to the agent to
// push/delivered.jsonl.
func LogDelivered(root, session, hook string, notes []Note) error {
	if len(notes) == 0 {
		return nil
	}
	if err := os.MkdirAll(Dir(root), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(Dir(root), "delivered.jsonl"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	enc := json.NewEncoder(f)
	now := time.Now().UTC()
	for _, n := range notes {
		if err := enc.Encode(Delivery{Note: n, Session: session, Hook: hook, Delivered: now}); err != nil {
			return err
		}
	}
	return nil
}

// State is what a session's checks remember between runs.
type State struct {
	ToolUses int             `json:"tool_uses"`
	Pushed   map[string]bool `json:"pushed"`   // fact ids already pushed to this session
	Digested bool            `json:"digested"` // this session has had its shares digest
}

// LoadState reads the session's state; a missing or unreadable file is
// a fresh state.
func LoadState(root, session string) State {
	s := State{Pushed: map[string]bool{}}
	p := sessionPath(root, session, ".state.json")
	if p == "" {
		return s
	}
	if b, err := os.ReadFile(p); err == nil {
		_ = json.Unmarshal(b, &s)
	}
	if s.Pushed == nil {
		s.Pushed = map[string]bool{}
	}
	return s
}

// SaveState writes the session's state.
func SaveState(root, session string, s State) error {
	p := sessionPath(root, session, ".state.json")
	if p == "" {
		return fmt.Errorf("push: unusable session id %q", session)
	}
	return writeJSON(p, s)
}

// CountToolUse bumps the session's tool-use count and reports whether
// this use is a multiple of every, the "every N actions" trigger.
func CountToolUse(root, session string, every int) bool {
	s := LoadState(root, session)
	s.ToolUses++
	if SaveState(root, session, s) != nil || every <= 0 {
		return false
	}
	return s.ToolUses%every == 0
}

// lockTTL bounds how long a crashed check can hold a session's lock.
const lockTTL = 2 * time.Minute

// TryLock takes the session's check lock, so at most one check runs per
// session; ok is false when another check holds it. Call release when
// the check is done.
func TryLock(root, session string) (release func(), ok bool) {
	p := sessionPath(root, session, ".lock")
	if p == "" {
		return nil, false
	}
	if err := os.MkdirAll(Dir(root), 0o700); err != nil {
		return nil, false
	}
	f, err := os.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if errors.Is(err, os.ErrExist) {
		if fi, serr := os.Stat(p); serr == nil && time.Since(fi.ModTime()) > lockTTL {
			os.Remove(p)
			f, err = os.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		}
	}
	if err != nil {
		return nil, false
	}
	f.Close()
	return func() { os.Remove(p) }, true
}

// digestCursor is when the last shares digest was made, across
// sessions, so each share is counted in one digest.
type digestCursor struct {
	Since time.Time `json:"since"`
}

// DigestSince returns the cutoff for the next shares digest: the last
// digest's time, or fallback ago when there has been none.
func DigestSince(root string, now time.Time, fallback time.Duration) time.Time {
	var c digestCursor
	if b, err := os.ReadFile(filepath.Join(Dir(root), "digest.json")); err == nil {
		_ = json.Unmarshal(b, &c)
	}
	if c.Since.IsZero() || c.Since.After(now) {
		return now.Add(-fallback)
	}
	return c.Since
}

// MarkDigested records a digest made at now.
func MarkDigested(root string, now time.Time) error {
	return writeJSON(filepath.Join(Dir(root), "digest.json"), digestCursor{Since: now.UTC()})
}

func writeJSON(p string, v any) error {
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(p), filepath.Base(p)+".tmp*")
	if err != nil {
		return err
	}
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	return os.Rename(tmp.Name(), p)
}
