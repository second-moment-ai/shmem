package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/second-moment-ai/shmem/internal/ignore"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/shareclient"
	shsync "github.com/second-moment-ai/shmem/internal/sync"
)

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

// ignoreServer is the account's rule files on the server.
type ignoreServer interface {
	Files(ctx context.Context) ([]ignore.RuleFile, error)
	Set(ctx context.Context, tag, content, version string) (string, error)
}

// ignoreSyncState is what the last sync saw, per server.
type ignoreSyncState struct {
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

// ignoreSyncReport says what one sync changed.
type ignoreSyncReport struct {
	Uploaded, Downloaded, Merged []string
	Unsupported                  bool
	Skipped                      bool
}

// ignoreRecheck is how often an unchanged machine asks the server for
// edits made elsewhere.
const ignoreRecheck = 10 * time.Minute

func ignoreSyncStatePath(root string) string { return filepath.Join(root, "ignore-sync.json") }

func loadIgnoreSyncState(root string) ignoreSyncState {
	var st ignoreSyncState
	if data, err := os.ReadFile(ignoreSyncStatePath(root)); err == nil {
		_ = json.Unmarshal(data, &st)
	}
	return st
}

func saveIgnoreSyncState(root string, st ignoreSyncState) error {
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	tmp := ignoreSyncStatePath(root) + ".tmp"
	if err := os.WriteFile(tmp, data, 0600); err != nil {
		return err
	}
	return os.Rename(tmp, ignoreSyncStatePath(root))
}

func rulesHash(content string) string {
	sum := sha256.Sum256([]byte(ignore.UserRules(content)))
	return hex.EncodeToString(sum[:8])
}

// localIgnoreSig fingerprints this machine's rule files, so a sync can
// skip the server when nothing changed here and it checked recently.
func localIgnoreSig(files []ignore.RuleFile) string {
	h := sha256.New()
	for _, f := range files {
		fmt.Fprintf(h, "%s\x00%s\x00", f.Tag, f.Version)
	}
	return hex.EncodeToString(h.Sum(nil)[:8])
}

// syncIgnoreRules reconciles this machine's rule files with the signed-in
// account's. With no remote it does nothing. force skips the recheck
// interval.
func syncIgnoreRules(ctx context.Context, force bool) (ignoreSyncReport, error) {
	r, ok := shareclient.Remote()
	if !ok {
		return ignoreSyncReport{Skipped: true}, nil
	}
	// The state belongs to one account on one server: signing in as
	// another account starts over rather than reading the old account's
	// files as edits.
	server := r.URL
	if account := shsync.CachedAccount(""); account != "" {
		server += " " + account
	}
	rep, err := syncIgnoreRulesWith(ctx, projects.GetShmemRoot(), server, remoteIgnoreServer{}, force)
	return rep, unreachableError(r.URL, err)
}

// ignoreUnsupported reports a server that can't keep this account's rule
// files: an older release without the tools, or an account without a
// root of its own.
func ignoreUnsupported(err error) bool {
	return isUnknownToolErr(err) || strings.Contains(err.Error(), "doesn't keep .shmemignore rules")
}

func syncIgnoreRulesWith(ctx context.Context, root, server string, srv ignoreServer, force bool) (ignoreSyncReport, error) {
	var rep ignoreSyncReport
	for _, f := range mustReadRuleFiles(root) {
		_, _ = ignore.ReplaceShippedDefault(ignore.RuleFilePath(root, f.Tag))
	}
	local, err := ignore.ReadRuleFiles(root)
	if err != nil {
		return rep, err
	}
	st := loadIgnoreSyncState(root)
	if st.Server != server {
		st = ignoreSyncState{Server: server}
	}
	if st.Base == nil {
		st.Base = map[string]string{}
	}
	sig := localIgnoreSig(local)
	if !force && sig == st.LocalSig && time.Since(st.CheckedAt) < ignoreRecheck {
		rep.Skipped = true
		return rep, nil
	}

	remote, err := srv.Files(ctx)
	if err != nil {
		if ignoreUnsupported(err) {
			st.Unsupported, st.LocalSig, st.CheckedAt = true, sig, time.Now()
			rep.Unsupported = true
			return rep, saveIgnoreSyncState(root, st)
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
				return rep, fmt.Errorf("uploading .shmemignore (%s): %w", tagLabel(tag), err)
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
				return rep, fmt.Errorf("uploading .shmemignore (%s): %w", tagLabel(tag), err)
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
	st.LocalSig = localIgnoreSig(mustReadRuleFiles(root))
	return rep, saveIgnoreSyncState(root, st)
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
		return fmt.Errorf(".shmemignore (%s) changed during sync; it will sync next time", tagLabel(tag))
	}
	return err
}

func tagLabel(tag string) string {
	if tag == "" {
		return "global"
	}
	return "project " + tag
}

// remoteIgnoreServer is the default remote's rule-file tools.
type remoteIgnoreServer struct{}

func (remoteIgnoreServer) Files(ctx context.Context) ([]ignore.RuleFile, error) {
	out, err := shareclient.Call(ctx, "get_ignore_rules", nil, nil)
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

func (remoteIgnoreServer) Set(ctx context.Context, tag, content, version string) (string, error) {
	out, err := shareclient.Call(ctx, "set_ignore_rules", map[string]any{"tag": tag, "content": content, "version": version}, nil)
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

// printIgnoreMerge tells the user when a sync merged rule files.
func printIgnoreMerge(rep ignoreSyncReport) {
	for _, tag := range rep.Merged {
		fmt.Fprintf(os.Stderr, "note: your %s .shmemignore changed here and on another machine; it now has the rules from both (%s).\n",
			tagLabel(tag), ignore.RuleFilePath(projects.GetShmemRoot(), tag))
	}
}
