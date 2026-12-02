package shareclient

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/staging"
)

// The server sweeps the account after its writes arrive, so what a sweep
// nominates or auto-shares reaches the agent from here: a fetch moves the
// server's share_updates into a local inbox, and the local surfaces (the
// UserPromptSubmit hook, a local shmem-mcp's tool results) deliver the
// inbox. Fetches are rate-limited, and skipped for an account whose
// sharing was last seen off.

const (
	// UpdatesEvery bounds the fetches: the server sweeps at most about
	// once a minute.
	UpdatesEvery = time.Minute
	// sharingRecheck is how often an account whose sharing was off is
	// asked again, in case it was turned on from another client.
	sharingRecheck = 24 * time.Hour
)

// Inbox is the local inbox of updates not yet delivered.
type Inbox struct {
	Fetched    time.Time `json:"fetched"`
	AutoShared []Update  `json:"auto_shared,omitempty"`
	Drafts     []Update  `json:"nominations,omitempty"`
	// Notices are messages for the user from a background move of this
	// machine's sharing setup, which has no terminal to print them to.
	Notices []string `json:"notices,omitempty"`
}

// Empty reports whether the inbox holds nothing to deliver.
func (in Inbox) Empty() bool {
	return len(in.AutoShared) == 0 && len(in.Drafts) == 0 && len(in.Notices) == 0
}

// Update is one item of share_updates' response.
type Update struct {
	ID        string `json:"id"`
	Title     string `json:"title"`
	Target    string `json:"target,omitempty"`
	Facts     int    `json:"facts"`
	Distilled bool   `json:"distilled,omitempty"`
	Form      string `json:"form,omitempty"` // empty from an older server
	Ships     int    `json:"ships,omitempty"`
	Note      string `json:"note,omitempty"`
}

// Kind words what the nomination ships, as the server's lists do
// (staging.KindOf). An older server sends no form or count: a
// narration then reads without its shipped count, and a redacted span
// as a span.
func (u Update) Kind() string {
	narrated := u.Distilled || u.Form == staging.FormNarrate
	return staging.KindOf(u.Facts, narrated, !narrated && u.Form == staging.FormRedact, u.Ships)
}

func inboxPath() string { return filepath.Join(projects.GetShmemRoot(), "share-inbox.json") }

// LoadInbox reads the inbox.
func LoadInbox() Inbox {
	var in Inbox
	if data, err := os.ReadFile(inboxPath()); err == nil {
		_ = json.Unmarshal(data, &in)
	}
	return in
}

// SaveInbox writes the inbox, replacing it whole so a reader never sees
// part of it.
func SaveInbox(in Inbox) {
	data, _ := json.Marshal(in)
	path := inboxPath()
	tmp := fmt.Sprintf("%s.%d.tmp", path, os.Getpid())
	if err := os.WriteFile(tmp, data, 0600); err != nil {
		return
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
	}
}

// updateInbox applies fn to the inbox under the inbox lock. The fetch,
// the hooks and a local shmem-mcp all change the inbox, from separate
// processes; the lock keeps one from saving over another's change.
func updateInbox(fn func(*Inbox)) {
	_ = withInboxLock(func() error {
		in := LoadInbox()
		fn(&in)
		SaveInbox(in)
		return nil
	})
}

// TakeInbox empties the inbox, returning what it held.
func TakeInbox() Inbox {
	var took Inbox
	updateInbox(func(in *Inbox) {
		took = *in
		*in = Inbox{Fetched: in.Fetched}
	})
	return took
}

// AddNotice queues a message for the user, for the hooks to deliver.
func AddNotice(msg string) {
	updateInbox(func(in *Inbox) { in.Notices = append(in.Notices, msg) })
}

// FetchDue reports whether a fetch would run now.
func FetchDue() bool {
	r, ok := Remote()
	if !ok {
		return false
	}
	if c, seen := loadAccount()[r.URL]; seen && !c.Enabled && time.Since(c.Checked) < sharingRecheck {
		return false
	}
	return time.Since(LoadInbox().Fetched) >= UpdatesEvery
}

// CallFunc calls a sharing tool, as Call does.
type CallFunc func(ctx context.Context, tool string, args map[string]any, dst any) (string, error)

// FetchUpdates moves the server's new share updates into the inbox, when
// a fetch is due (see FetchDue), through call.
func FetchUpdates(ctx context.Context, call CallFunc) error {
	if !FetchDue() {
		return nil
	}
	updateInbox(func(in *Inbox) { in.Fetched = time.Now().UTC() })

	out, err := call(ctx, "share_updates", nil, nil)
	if err != nil {
		// Sharing off for the account or on the server, or a server from
		// before sharing moved there: ask again daily, not every minute.
		if msg := err.Error(); strings.Contains(msg, "sharing is off for your account") ||
			strings.Contains(msg, "sharing is not enabled on this server") ||
			strings.Contains(msg, "sharing is off on this machine") ||
			strings.Contains(msg, "unknown tool") {
			SetCachedSharing(false)
			return nil
		}
		return err
	}
	var got struct {
		AutoShared []Update `json:"auto_shared"`
		Drafts     []Update `json:"nominations"`
		// Notices are messages for the user from the server, such as an
		// invitation to an organization or a group.
		Notices []string `json:"notices"`
		// Sharing is "off" when the account has sharing off and the
		// server answered only to deliver notices.
		Sharing string `json:"sharing"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		return fmt.Errorf("unrecognized share_updates response: %w", err)
	}
	SetCachedSharing(got.Sharing != "off")
	updateInbox(func(in *Inbox) {
		in.AutoShared = append(in.AutoShared, got.AutoShared...)
		in.Drafts = append(in.Drafts, got.Drafts...)
		in.Notices = append(in.Notices, got.Notices...)
	})
	return nil
}

// accountState is the account's sharing setting as last seen, per
// remote URL, so the local surfaces don't ask a server where it's off.
type accountState struct {
	Enabled bool      `json:"enabled"`
	Checked time.Time `json:"checked"`
}

func accountPath() string { return filepath.Join(projects.GetShmemRoot(), "share-account.json") }

func loadAccount() map[string]accountState {
	st := map[string]accountState{}
	if data, err := os.ReadFile(accountPath()); err == nil {
		_ = json.Unmarshal(data, &st)
	}
	return st
}

// SetCachedSharing records the account's sharing setting on the default
// remote, as just set or seen.
func SetCachedSharing(enabled bool) {
	r, ok := Remote()
	if !ok {
		return
	}
	st := loadAccount()
	st[r.URL] = accountState{Enabled: enabled, Checked: time.Now().UTC()}
	data, _ := json.Marshal(st)
	_ = os.WriteFile(accountPath(), data, 0600)
}
