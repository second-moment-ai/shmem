package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/remotedb"
	"github.com/second-moment-ai/shmem/internal/remotes"
	"github.com/second-moment-ai/shmem/internal/shareclient"
	"github.com/second-moment-ai/shmem/internal/sharing"
	"github.com/second-moment-ai/shmem/internal/staging"
)

// The CLI's sharing verbs call the server's sharing tools, the same ones
// an agent calls: one engine, on the server, behind every client.

// shareTool calls a sharing tool on the default remote, decoding its
// structured result into dst when given, and returns its text. A
// variable so tests can answer for the server.
var shareTool = shareclient.Call

// shareCallTool is shareTool for text-only results.
func shareCallTool(ctx context.Context, tool string, args map[string]any) (string, error) {
	return shareTool(ctx, tool, args, nil)
}

// reachableRefs lists the other accounts' projects the user can reach,
// for checking rule targets; ok=false when the server can't say.
func reachableRefs(ctx context.Context) ([]string, bool) {
	store, err := remotes.Load()
	if err != nil {
		return nil, false
	}
	r, ok := store.DefaultRemote()
	if !ok {
		return nil, false
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	conn, err := remotedb.New(ctx, remotedb.Config{URL: r.URL, Bearer: r.Bearer()})
	if err != nil {
		return nil, false
	}
	defer conn.Close()
	refs, err := conn.ListSharedProjects(ctx)
	return refs, err == nil
}

// requireShareServer is the sharing verbs' pre-run: they need a server,
// and the first one run against a server moves this machine's sharing
// setup there.
func requireShareServer(cmd *cobra.Command, _ []string) error {
	if !hostedEnabled() {
		return staging.ErrNoServer
	}
	ensureShareWorkspaceMoved(cmd.Context())
	return nil
}

// shareErr restates a server's sharing error for the CLI.
func shareErr(err error) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	if i := strings.Index(msg, " returned error: "); i >= 0 && strings.HasPrefix(msg, "remotedb: ") {
		msg = msg[i+len(" returned error: "):]
	}
	switch {
	case strings.Contains(msg, "sharing is off for your account"):
		return errors.New("sharing is off for your account on this server; turn it on with: shmem share enable")
	case errors.Is(err, staging.ErrNoServer):
		return err
	}
	return errors.New(msg)
}

// shareResult is share_facts' structured result.
type shareResult struct {
	FactIDs        []string `json:"fact_ids"`
	Snippet        string   `json:"snippet"`
	Target         string   `json:"target"`
	RedactionNotes []string `json:"redaction_notes"`
	GrantWarning   string   `json:"grant_warning"`
}

// unshareResult is unshare_facts' structured result.
type unshareResult struct {
	Unshared  int      `json:"unshared"`
	From      []string `json:"from"`
	Failed    []string `json:"failed"`
	RemainsIn []string `json:"remains_in"`
}

// distillResult is distill_facts' structured result.
type distillResult struct {
	FactID  string `json:"fact_id"`
	Sources int    `json:"sources"`
	Content string `json:"content"`
}

// showView is share_show's result: a fact (where it's visible) or a
// nomination (what sharing it would ship).
type showView struct {
	Kind        string              `json:"kind"`
	ID          string              `json:"id"`
	Snippet     string              `json:"snippet"`
	Placements  []sharing.Placement `json:"placements"`
	Title       string              `json:"title"`
	Rule        string              `json:"rule"`
	Target      string              `json:"target"`
	Status      string              `json:"status"`
	Staged      bool                `json:"staged"`
	Distilled   bool                `json:"distilled"`
	SourceCount int                 `json:"source_count"`
	Dropped     []string            `json:"dropped"`
	Content     string              `json:"content"`
	HasMore     bool                `json:"has_more"`
	NextOffset  int                 `json:"next_offset"`
}

func (v showView) body() string { return v.Content }

// shareShow fetches a fact's or nomination's view, its whole content
// included.
func shareShow(ctx context.Context, id string) (showView, error) {
	var v showView
	offset := 0
	var content strings.Builder
	for {
		out, err := shareCallTool(ctx, "share_show", map[string]any{"fact_id": id, "offset": offset, "limit": 1 << 20})
		if err != nil {
			return v, shareErr(err)
		}
		var page showView
		if err := json.Unmarshal([]byte(out), &page); err != nil {
			return v, fmt.Errorf("unrecognized share_show response: %w", err)
		}
		content.WriteString(page.Content)
		if offset == 0 {
			v = page
		}
		if !page.HasMore || page.NextOffset <= offset {
			break
		}
		offset = page.NextOffset
	}
	v.Content = content.String()
	return v, nil
}

// --- shmem share enable / disable ---

func newShareEnableCmd(enable bool) *cobra.Command {
	use, short := "enable", "Turn sharing on for your account on the server"
	if !enable {
		use, short = "disable", "Turn sharing off for your account on the server"
	}
	return &cobra.Command{
		Use:   use,
		Short: short,
		Long: `Turns sharing on (or off) for your account on your shmem server.

With it on, the server runs your share rules over the facts you store
and nominates what may be worth sharing; only share-mode rules you
wrote share without asking. That sends your facts to the server's LLM
provider. Turning it off stops the scans and the sharing verbs; nothing
already shared is retracted.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			out, err := shareCallTool(cmd.Context(), "set_sharing", map[string]any{"enabled": enable})
			if err != nil {
				return shareErr(err)
			}
			setCachedSharing(enable)
			if enable {
				fmt.Println("Sharing is on for your account. The server scans your facts against your share rules")
				fmt.Println("(shmem share rules) with its LLM provider and nominates what may be worth sharing;")
				fmt.Println("review with: shmem share")
				return nil
			}
			fmt.Println(out)
			return nil
		},
	}
}

// --- Updates from the server's sweeps, for the hooks ---

// The server sweeps the account after its writes arrive, so what a
// sweep nominates or auto-shares reaches the agent through the hooks:
// the Stop hook starts a detached fetch of the server's share_updates
// into a local inbox, and the UserPromptSubmit hook delivers the inbox
// with the user's next message (scanDelta). The prompt path itself
// never waits on the network.

const (
	// updatesEvery bounds the fetches: the server sweeps at most about
	// once a minute.
	updatesEvery = time.Minute
	// sharingRecheck is how often an account whose sharing was off is
	// asked again, in case it was turned on from another client.
	sharingRecheck = 24 * time.Hour
)

// shareInbox is the local inbox of updates not yet delivered.
type shareInbox struct {
	Fetched    time.Time     `json:"fetched"`
	AutoShared []shareUpdate `json:"auto_shared,omitempty"`
	Drafts     []shareUpdate `json:"nominations,omitempty"`
}

// shareUpdate is one item of share_updates' response.
type shareUpdate struct {
	ID        string `json:"id"`
	Title     string `json:"title"`
	Target    string `json:"target,omitempty"`
	Facts     int    `json:"facts"`
	Distilled bool   `json:"distilled,omitempty"`
	Note      string `json:"note,omitempty"`
}

func shareInboxPath() string { return projects.GetShmemRoot() + "/share-inbox.json" }

func loadShareInbox() shareInbox {
	var in shareInbox
	if data, err := os.ReadFile(shareInboxPath()); err == nil {
		_ = json.Unmarshal(data, &in)
	}
	return in
}

func saveShareInbox(in shareInbox) {
	data, _ := json.Marshal(in)
	_ = os.WriteFile(shareInboxPath(), data, 0600)
}

// cachedSharing is the account's sharing setting as last seen, per
// remote, so the hooks don't ask a server where it's off.
type cachedSharing struct {
	Enabled bool      `json:"enabled"`
	Checked time.Time `json:"checked"`
}

func setCachedSharing(enabled bool) {
	store, err := remotes.Load()
	if err != nil {
		return
	}
	r, ok := store.DefaultRemote()
	if !ok {
		return
	}
	st := loadShareMoveState()
	if st.Sharing == nil {
		st.Sharing = map[string]cachedSharing{}
	}
	st.Sharing[r.URL] = cachedSharing{Enabled: enabled, Checked: time.Now().UTC()}
	_ = saveShareMoveState(st)
}

// fetchShareUpdates moves the server's new share updates into the local
// inbox: at most once per updatesEvery, and for an account whose sharing
// was off, once per sharingRecheck.
func fetchShareUpdates(ctx context.Context) error {
	store, err := remotes.Load()
	if err != nil {
		return err
	}
	r, ok := store.DefaultRemote()
	if !ok {
		return nil
	}
	st := loadShareMoveState()
	if c, seen := st.Sharing[r.URL]; seen && !c.Enabled && time.Since(c.Checked) < sharingRecheck {
		return nil
	}
	in := loadShareInbox()
	if time.Since(in.Fetched) < updatesEvery {
		return nil
	}
	in.Fetched = time.Now().UTC()
	saveShareInbox(in)

	if err := moveShareWorkspace(ctx, os.Stderr); err != nil && !errNoServerSharing(err) {
		return err
	}
	var got struct {
		AutoShared []shareUpdate `json:"auto_shared"`
		Drafts     []shareUpdate `json:"nominations"`
	}
	out, err := shareCallTool(ctx, "share_updates", nil)
	if err != nil {
		if errNoServerSharing(err) || strings.Contains(err.Error(), "sharing is off for your account") {
			setCachedSharing(false)
			return nil
		}
		return err
	}
	setCachedSharing(true)
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		return fmt.Errorf("unrecognized share_updates response: %w", err)
	}
	in = loadShareInbox()
	in.AutoShared = append(in.AutoShared, got.AutoShared...)
	in.Drafts = append(in.Drafts, got.Drafts...)
	saveShareInbox(in)
	return nil
}

// takeShareInbox empties the local inbox, returning what it held.
func takeShareInbox() shareInbox {
	in := loadShareInbox()
	if len(in.AutoShared) == 0 && len(in.Drafts) == 0 {
		return in
	}
	saveShareInbox(shareInbox{Fetched: in.Fetched})
	return in
}

// newShareFetchUpdatesCmd is the hidden command the Stop hook runs
// detached to fill the inbox.
func newShareFetchUpdatesCmd() *cobra.Command {
	return &cobra.Command{
		Use:    "fetch-updates",
		Short:  "Fetch what the server's share scans produced into the local inbox (run by the Stop hook)",
		Hidden: true,
		Args:   cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, cancel := context.WithTimeout(cmd.Context(), time.Minute)
			defer cancel()
			_ = fetchShareUpdates(ctx) // detached: never noisy, never fatal
			return nil
		},
	}
}
