// Package ignoresync keeps this machine's .shmemignore files in step
// with the signed-in account's copies on the server.
//
// Signed in, this machine's .shmemignore files are the account's: each
// sync reconciles them with the copies on the server, which filter the
// account's shares and connector writes, and which every other machine
// pulls for its own capture. People edit the files directly, so the sync
// works from what changed since the last one:
//
//   - only the local file changed: upload it
//   - only the server's changed: write it here
//   - both changed (or a first sync with both sides set): keep every rule
//     from both, write the result to both, and say so
//
// An untouched copy of a shipped default holds none of the user's rules
// (they're built in), so it counts as empty and is rewritten as the stub.
//
// The server filters a share with its copy, so every client that shares
// through it runs BeforeShare first: an edit made here a moment ago
// must be on the server before the share it was meant to filter.
package ignoresync

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/second-moment-ai/shmem/internal/ignore"
	"github.com/second-moment-ai/shmem/internal/login"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/shareclient"
	shsync "github.com/second-moment-ai/shmem/internal/sync"
)

// Server is the account's rule files on the server.
type Server interface {
	Files(ctx context.Context) ([]ignore.RuleFile, error)
	Set(ctx context.Context, tag, content, version string) (string, error)
}

// State is what the last sync saw, per server.
type State struct {
	Server string `json:"server"`
	// Base maps a tag to the hash of its rules as of the last sync.
	Base      map[string]string `json:"base"`
	LocalSig  string            `json:"local_sig,omitempty"`
	CheckedAt time.Time         `json:"checked_at,omitempty"`
	SyncedAt  time.Time         `json:"synced_at,omitempty"`
	// Unsupported is set when the server has no rule-file tools.
	Unsupported bool      `json:"unsupported,omitempty"`
	MergedTags  []string  `json:"merged_tags,omitempty"`
	MergedAt    time.Time `json:"merged_at,omitempty"`
}

// Report says what one sync changed.
type Report struct {
	Uploaded, Downloaded, Merged []string
	Unsupported                  bool
	Skipped                      bool
}

// When says when a sync asks the server.
type When int

const (
	// Due asks when something changed here, or Recheck has passed
	// since the last check: hooks and background pulls, which also
	// bring edits made on other machines.
	Due When = iota
	// Now always asks: shmem ignore, shmem pull.
	Now
	// Edited asks only when something changed here since the last
	// sync, or the server couldn't keep rules last time: before a
	// share, which needs this machine's edits on the server and nothing
	// more. With no edit it costs no server call.
	Edited
)

// Recheck is how often an unchanged machine asks the server for edits
// made elsewhere.
const Recheck = 10 * time.Minute

// StateName names the record of what the last sync saw: a row of the
// machine's local state (see projects.ReadLocalState), under the name
// its file had in older releases.
const StateName = "ignore-sync.json"

// LoadState reads what the last sync saw.
func LoadState(root string) State {
	var st State
	if data, ok := projects.ReadLocalStateAt(root, StateName); ok {
		_ = json.Unmarshal(data, &st)
	}
	return st
}

func saveState(root string, st State) error {
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	return projects.WriteLocalStateAt(root, StateName, data)
}

func rulesHash(content string) string {
	sum := sha256.Sum256([]byte(ignore.UserRules(content)))
	return hex.EncodeToString(sum[:8])
}

// localSig fingerprints this machine's rule files, so a sync can skip
// the server when nothing changed here.
func localSig(files []ignore.RuleFile) string {
	h := sha256.New()
	for _, f := range files {
		fmt.Fprintf(h, "%s\x00%s\x00", f.Tag, f.Version)
	}
	return hex.EncodeToString(h.Sum(nil)[:8])
}

// Sync reconciles this machine's rule files with the signed-in
// account's. With no remote it does nothing.
func Sync(ctx context.Context, when When) (Report, error) {
	server, _, ok := defaultServer()
	if !ok {
		return Report{Skipped: true}, nil
	}
	return SyncWith(ctx, projects.GetShmemRoot(), server, RemoteServer{}, when)
}

// defaultServer is the default remote's state key and host.
func defaultServer() (server, host string, ok bool) {
	r, ok := shareclient.Remote()
	if !ok {
		return "", "", false
	}
	return ServerKey(r.URL), login.HostOf(r.URL), true
}

// ServerKey keys the sync state for the server at url. The state
// belongs to one account on one server: signing in as another account
// starts over rather than reading the old account's files as edits.
func ServerKey(url string) string {
	if account := shsync.CachedAccount(""); account != "" {
		return url + " " + account
	}
	return url
}

// BeforeShare sends this machine's .shmemignore edits to the default
// remote before a share through it: the server filters a share with the
// account's copy of the rules, so a rule added here and not yet synced
// would not apply. With nothing edited since the last sync it costs no
// server call. See BeforeShareWith.
func BeforeShare(ctx context.Context) (Report, error) {
	server, host, ok := defaultServer()
	if !ok {
		return Report{Skipped: true}, nil
	}
	return BeforeShareWith(ctx, projects.GetShmemRoot(), server, host, RemoteServer{})
}

// BeforeShareWith is BeforeShare against srv, named host for people. It
// fails closed: if the edits can't be sent, it returns a
// *ShareBlockedError and the share must not go ahead. A server that
// keeps no rules for the account (an older release, or an account
// without a root of its own) doesn't block it: there is no copy there
// to be stale.
func BeforeShareWith(ctx context.Context, root, server, host string, srv Server) (Report, error) {
	rep, err := SyncWith(ctx, root, server, srv, Edited)
	if err != nil {
		return rep, &ShareBlockedError{Host: host, Err: err}
	}
	return rep, nil
}

// ShareBlockedError is a share refused because this machine's
// .shmemignore edits couldn't be synced to the server first.
type ShareBlockedError struct {
	Host string
	Err  error
}

func (e *ShareBlockedError) Error() string {
	return fmt.Sprintf("nothing was shared: %s filters shares with its copy of your .shmemignore rules, and the edits made on this machine couldn't be synced to it first (%v). Try again once it's reachable; shmem ignore shows the sync", e.Host, e.Err)
}

func (e *ShareBlockedError) Unwrap() error { return e.Err }

// Unsupported reports a server that can't keep this account's rule
// files: an older release without the tools, or an account without a
// root of its own.
func Unsupported(err error) bool {
	return unknownTool(err) || strings.Contains(err.Error(), "doesn't keep .shmemignore rules")
}

// unknownTool matches the SDK's untyped "tool doesn't exist" error, as
// the CLI's isUnknownToolErr does.
func unknownTool(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	for _, s := range []string{"unknown tool", "tool not found", "no such tool", "method not found"} {
		if strings.Contains(msg, s) {
			return true
		}
	}
	return false
}

// SyncWith is Sync against srv, with root's files and state, the state
// keyed by server.
func SyncWith(ctx context.Context, root, server string, srv Server, when When) (Report, error) {
	var rep Report
	for _, f := range mustReadRuleFiles(root) {
		_, _ = ignore.ReplaceShippedDefault(ignore.RuleFilePath(root, f.Tag))
	}
	local, err := ignore.ReadRuleFiles(root)
	if err != nil {
		return rep, err
	}
	st := LoadState(root)
	if st.Server != server {
		st = State{Server: server}
	}
	if st.Base == nil {
		st.Base = map[string]string{}
	}
	sig := localSig(local)
	unchanged := sig == st.LocalSig
	switch when {
	case Due:
		if unchanged && time.Since(st.CheckedAt) < Recheck {
			rep.Skipped = true
			return rep, nil
		}
	case Edited:
		// The server may have been upgraded since it said it can't keep
		// rules, so a server that couldn't is asked again.
		if unchanged && !st.Unsupported {
			rep.Skipped = true
			return rep, nil
		}
	}

	remote, err := srv.Files(ctx)
	if err != nil {
		if Unsupported(err) {
			st.Unsupported, st.LocalSig, st.CheckedAt = true, sig, time.Now()
			rep.Unsupported = true
			return rep, saveState(root, st)
		}
		return rep, err
	}
	st.Unsupported = false

	localBy := map[string]ignore.RuleFile{}
	remoteBy := map[string]ignore.RuleFile{}
	tagSet := map[string]bool{"": true}
	for _, f := range local {
		localBy[f.Tag], tagSet[f.Tag] = f, true
	}
	for _, f := range remote {
		if ignore.ValidTag(f.Tag) {
			remoteBy[f.Tag], tagSet[f.Tag] = f, true
		}
	}
	for tag := range st.Base {
		tagSet[tag] = true
	}
	tags := make([]string, 0, len(tagSet))
	for tag := range tagSet {
		tags = append(tags, tag)
	}
	sort.Strings(tags)

	for _, tag := range tags {
		l, s := localBy[tag], remoteBy[tag]
		hL, hS := rulesHash(l.Content), rulesHash(s.Content)
		base, hasBase := st.Base[tag]
		uL, uS := ignore.UserRules(l.Content), ignore.UserRules(s.Content)
		switch {
		case hL == hS:
			st.Base[tag] = hL
		case (hasBase && hS == base) || (!hasBase && uS == ""):
			upload := l.Content
			if uL == "" {
				upload = ""
			}
			if _, err := srv.Set(ctx, tag, upload, s.Version); err != nil {
				return rep, fmt.Errorf("uploading .shmemignore (%s): %w", TagLabel(tag), err)
			}
			st.Base[tag] = hL
			rep.Uploaded = append(rep.Uploaded, tag)
		case (hasBase && hL == base) || (!hasBase && uL == ""):
			if err := writeLocalRuleFile(root, tag, s.Content, l.Version); err != nil {
				return rep, err
			}
			st.Base[tag] = hS
			rep.Downloaded = append(rep.Downloaded, tag)
		default:
			mine := l.Content
			if uL == "" {
				mine = ""
			}
			merged := ignore.MergeRuleFiles(mine, s.Content)
			if _, err := srv.Set(ctx, tag, merged, s.Version); err != nil {
				return rep, fmt.Errorf("uploading .shmemignore (%s): %w", TagLabel(tag), err)
			}
			if err := writeLocalRuleFile(root, tag, merged, l.Version); err != nil {
				return rep, err
			}
			st.Base[tag] = rulesHash(merged)
			rep.Merged = append(rep.Merged, tag)
		}
		if st.Base[tag] == rulesHash("") && l.Content == "" && s.Content == "" {
			delete(st.Base, tag)
		}
	}

	now := time.Now()
	st.CheckedAt, st.SyncedAt = now, now
	if len(rep.Merged) > 0 {
		st.MergedTags, st.MergedAt = rep.Merged, now
	}
	st.LocalSig = localSig(mustReadRuleFiles(root))
	return rep, saveState(root, st)
}

func mustReadRuleFiles(root string) []ignore.RuleFile {
	files, _ := ignore.ReadRuleFiles(root)
	return files
}

// writeLocalRuleFile writes the account's version of a rule file here.
// A global file with no rules becomes the stub; a project file with none
// is removed.
func writeLocalRuleFile(root, tag, content, version string) error {
	if ignore.UserRules(content) == "" {
		if tag == "" {
			content = ignore.StubRules
		} else {
			content = ""
		}
	}
	_, err := ignore.WriteRuleFile(root, tag, content, version)
	if errors.Is(err, ignore.ErrRuleFileConflict) {
		return fmt.Errorf(".shmemignore (%s) changed during sync; it will sync next time", TagLabel(tag))
	}
	return err
}

// TagLabel names a rule file's scope for people.
func TagLabel(tag string) string {
	if tag == "" {
		return "global"
	}
	return "project " + tag
}

// RemoteServer is a server's rule-file tools, reached through Call (the
// default remote's when nil).
type RemoteServer struct {
	Call func(ctx context.Context, tool string, args map[string]any, dst any) (string, error)
}

func (s RemoteServer) call(ctx context.Context, tool string, args map[string]any) (string, error) {
	if s.Call != nil {
		return s.Call(ctx, tool, args, nil)
	}
	return shareclient.Call(ctx, tool, args, nil)
}

func (s RemoteServer) Files(ctx context.Context) ([]ignore.RuleFile, error) {
	out, err := s.call(ctx, "get_ignore_rules", nil)
	if err != nil {
		return nil, err
	}
	var doc struct {
		Files []ignore.RuleFile `json:"files"`
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		return nil, fmt.Errorf("unrecognized get_ignore_rules response: %w", err)
	}
	return doc.Files, nil
}

func (s RemoteServer) Set(ctx context.Context, tag, content, version string) (string, error) {
	out, err := s.call(ctx, "set_ignore_rules", map[string]any{"tag": tag, "content": content, "version": version})
	if err != nil {
		return "", err
	}
	var res struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		return "", fmt.Errorf("unrecognized set_ignore_rules response: %w", err)
	}
	return res.Version, nil
}
