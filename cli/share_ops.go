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

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/ignoresync"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/remotedb"
	"github.com/second-moment-ai/shmem/internal/remotes"
	"github.com/second-moment-ai/shmem/internal/shareclient"
	"github.com/second-moment-ai/shmem/internal/sharing"
	"github.com/second-moment-ai/shmem/internal/staging"
	"github.com/second-moment-ai/shmem/internal/types"
)

// The CLI's sharing verbs call the server's sharing tools, the same ones
// an agent calls: one engine, on the server, behind every client.

// shareTool calls a sharing tool on the default remote, decoding its
// structured result into dst when given, and returns its text. A
// variable so tests can answer for the server.
var shareTool = func(ctx context.Context, tool string, args map[string]any, dst any) (string, error) {
	if err := beforeShareCall(ctx, tool); err != nil {
		return "", err
	}
	return shareclient.Call(ctx, tool, args, dst)
}

// beforeShareCall brings the server up to date with this machine before
// a sharing call that needs it.
func beforeShareCall(ctx context.Context, tool string) error {
	switch tool {
	case "share_facts", "distill_facts", "scan_shares", "import_share_history":
		// The facts must be on the server first: push writes still
		// queued here (an offline capture, a failed push), which a
		// moved nomination may name.
		flushQueuedWrites(ctx)
	}
	switch tool {
	case "share_facts", "scan_shares":
		// The server filters what these share (a scan, through
		// share-mode rules) with its copy of the .shmemignore rules: a
		// rule edited here must reach it first, or the share goes out
		// under the old rules. An edit that can't be sent stops it.
		return syncIgnoreBeforeShare(ctx)
	case "share_show":
		// The preview is filtered the same way; it shares nothing, so
		// an edit that can't be sent only leaves it stale, and the
		// share itself stops.
		_ = syncIgnoreBeforeShare(ctx)
	}
	return nil
}

// flushQueuedWrites pushes the pending queue to the default remote,
// best-effort.
func flushQueuedWrites(ctx context.Context) {
	memDB, err := db.Open(projects.GetActiveDBPath(), llm.NewMockLLM(), nil)
	if err != nil {
		return
	}
	defer memDB.Close()
	if s, closer := openHostedSync(memDB); s != nil {
		defer closer()
		_, _ = s.FlushPending(ctx)
	}
}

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
	if err == nil || errors.As(err, new(*ignoresync.ShareBlockedError)) {
		return err
	}
	msg := err.Error()
	if i := strings.Index(msg, " returned error: "); i >= 0 && strings.HasPrefix(msg, "remotedb: ") {
		msg = msg[i+len(" returned error: "):]
	}
	switch {
	case strings.Contains(msg, "sharing is off for your account"):
		return errors.New("sharing is off for your account on this server; turn it on with: shmem share enable")
	case isUnknownToolErr(err) || strings.Contains(msg, "sharing is off on this machine"):
		// A release from before sharing moved to the server: it lacks the
		// tools, or answers with its own machine's setting.
		return errors.New("your shmem server doesn't run sharing yet: sharing now runs on the server, and this one needs upgrading to a release with server-side sharing")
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
	SharedBy    string              `json:"shared_by"` // a teammate's fact: who shared it
	Title       string              `json:"title"`
	Rule        string              `json:"rule"`
	Target      string              `json:"target"`
	Status      string              `json:"status"`
	Staged      bool                `json:"staged"`
	Distilled   bool                `json:"distilled"`
	Redacted    bool                `json:"redacted"`     // a nomination that ships its span redacted
	NarratedWhy string              `json:"narrated_why"` // why a narrated nomination is narrated
	SourceCount int                 `json:"source_count"`
	Dropped     []string            `json:"dropped"`
	FactIDs     []string            `json:"fact_ids"`    // a nomination's facts
	SharedFact  string              `json:"shared_fact"` // what a shared nomination placed
	Facts       []struct {
		ID      string `json:"id"`
		Content string `json:"content"`
	} `json:"facts"`
	Permalinks []permalink `json:"permalinks"`
	Content    string      `json:"content"`
	HasMore    bool        `json:"has_more"`
	NextOffset int         `json:"next_offset"`
}

// permalink is one of share_show's permalinks: the link to a fact as it
// reached one target.
type permalink struct {
	Target  string `json:"target"`
	FactID  string `json:"fact_id"`
	Form    string `json:"form"`
	URL     string `json:"url"`
	Snippet string `json:"snippet"` // the shipped fact's own first line
}

func (v showView) body() string { return v.Content }

// shareShow fetches a fact's or nomination's view, its whole content
// included.
func shareShow(ctx context.Context, id string) (showView, error) {
	// A link names its fact: resolve it here too, for a server that
	// predates links.
	id = types.FactIDFromRef(id)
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
		// The move runs first, as for every sharing verb, but doesn't
		// carry this machine's setting over: the user is choosing it.
		PersistentPreRunE: func(cmd *cobra.Command, args []string) error {
			if !hostedEnabled() {
				return staging.ErrNoServer
			}
			ensureShareWorkspaceMoved(context.WithValue(cmd.Context(), noCarry{}, true))
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			out, err := shareCallTool(cmd.Context(), "set_sharing", map[string]any{"enabled": enable})
			if err != nil {
				return shareErr(err)
			}
			shareclient.SetCachedSharing(enable)
			if r, ok := shareclient.Remote(); ok {
				_ = markSharingCarried(r.URL)
			}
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

// fetchShareUpdates moves this machine's sharing setup to the server if
// it hasn't yet, then the server's new share updates into the local
// inbox (see shareclient.FetchUpdates), which the UserPromptSubmit hook
// delivers.
func fetchShareUpdates(ctx context.Context) error {
	if !shareclient.FetchDue() {
		return nil
	}
	// Detached, with no terminal: what the move has to tell the user
	// waits in the inbox for the hooks to deliver.
	var notices strings.Builder
	err := moveShareWorkspace(ctx, &notices)
	for _, line := range strings.Split(notices.String(), "\n") {
		if line = strings.TrimPrefix(strings.TrimSpace(line), "shmem: "); line != "" {
			shareclient.AddNotice(line)
		}
	}
	if err != nil && !serverKeepsNoRules(err) {
		return err
	}
	return shareclient.FetchUpdates(ctx, shareTool)
}

// newShareFetchUpdatesCmd is the hidden command the Stop hook runs
// detached to fill the inbox. An agent whose hooks can't add to its
// context (Muse) delivers the inbox with it instead: its polling script
// runs --check, and the agent that wakes runs --take. Both do nothing,
// quietly, on a machine with no account or with SHMEM_SCAN=off.
func newShareFetchUpdatesCmd() *cobra.Command {
	var check, take bool
	cmd := &cobra.Command{
		Use:    "fetch-updates",
		Short:  "Fetch what the server's share scans produced into the local inbox (run by the Stop hook)",
		Hidden: true,
		Args:   cobra.NoArgs,
		// Not requireShareServer: that moves the workspace with notices
		// to stderr, which is /dev/null here. fetchShareUpdates moves it.
		PersistentPreRunE: func(*cobra.Command, []string) error {
			if !hostedEnabled() && !check && !take {
				return staging.ErrNoServer
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, cancel := context.WithTimeout(cmd.Context(), time.Minute)
			defer cancel()
			if take {
				// Fetch first, or an update still on the server would be
				// told again at the next poll.
				if os.Getenv("SHMEM_SCAN") != "off" && hostedEnabled() {
					_ = fetchShareUpdates(ctx)
				}
				if text := scanDelta(); text != "" {
					fmt.Fprintln(cmd.OutOrStdout(), text)
				}
				return nil
			}
			if check && (os.Getenv("SHMEM_SCAN") == "off" || !hostedEnabled()) {
				return nil
			}
			err := fetchShareUpdates(ctx)
			if !check {
				return nil // detached: never noisy, never fatal
			}
			if !shareclient.LoadInbox().Empty() {
				fmt.Fprintln(cmd.OutOrStdout(), "shmem share updates are waiting")
				return nil
			}
			// The hook ignores this, except in a dry run, where it shows
			// that no update would ever arrive.
			return err
		},
	}
	cmd.Flags().BoolVar(&check, "check", false, "Fetch, then print a line if updates are waiting, leaving them there")
	cmd.Flags().BoolVar(&take, "take", false, "Fetch, then print the waiting updates, for an agent to tell its user, and clear them")
	cmd.MarkFlagsMutuallyExclusive("check", "take")
	return cmd
}
