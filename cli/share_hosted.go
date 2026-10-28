package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/remotes"
	"github.com/second-moment-ai/shmem/internal/staging"
)

// Hosted-mode sharing. With a remote, the sharing workspace (rules,
// nominations, the private ledger) lives on the server, in the account's
// root: sharing reaches nobody without a server, so the server is where
// one engine serves every client the account uses. The CLI reads and
// edits it through the server's sharing tools.

// shareCallTool calls a sharing tool on the default remote. A variable
// so tests can answer for the server.
var shareCallTool = callRemoteTool

// remoteShareRules fetches the account's share rules from the server.
func remoteShareRules(ctx context.Context) (staging.RulesDoc, error) {
	var doc staging.RulesDoc
	out, err := shareCallTool(ctx, "get_share_rules", nil)
	if err != nil {
		return doc, err
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		return doc, fmt.Errorf("unrecognized get_share_rules response: %w", err)
	}
	return doc, nil
}

// setRulesResult is set_share_rules' response.
type setRulesResult struct {
	Applied  bool     `json:"applied"`
	Version  string   `json:"version"`
	Warnings []string `json:"warnings,omitempty"`
}

// setRemoteShareRules writes the account's share rules on the server.
func setRemoteShareRules(ctx context.Context, content, version string, ifDefault bool) (setRulesResult, error) {
	var res setRulesResult
	args := map[string]any{"content": content, "version": version}
	if ifDefault {
		args["if_default"] = true
	}
	out, err := shareCallTool(ctx, "set_share_rules", args)
	if err != nil {
		return res, err
	}
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		return res, fmt.Errorf("unrecognized set_share_rules response: %w", err)
	}
	return res, nil
}

// mirrorRules keeps this machine's rules file a copy of the server's, so
// reading it locally shows what the server applies.
func mirrorRules(content string) {
	root := projects.GetShmemRoot()
	cur, err := staging.ReadRules(root)
	if err != nil || cur.Content == content {
		return
	}
	_, _ = staging.WriteRules(root, content, cur.Version)
}

// editRemoteShareRules is `shmem share rules --edit` in hosted mode:
// fetch the server's rules, edit them in $EDITOR, and write them back.
func editRemoteShareRules(ctx context.Context) error {
	doc, err := remoteShareRules(ctx)
	if err != nil {
		return err
	}
	dir := projects.GetShmemRoot()
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "share-rules-*.yml")
	if err != nil {
		return err
	}
	path := tmp.Name()
	defer os.Remove(path)
	if _, err := tmp.WriteString(doc.Content); err != nil {
		tmp.Close()
		return err
	}
	tmp.Close()
	for {
		if err := openInEditor(path); err != nil {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if string(data) == doc.Content {
			fmt.Println("No changes.")
			return nil
		}
		if _, perr := staging.ParseRules(data); perr != nil {
			// Rule-write time is the earliest a bad edit is knowable.
			if !confirm(fmt.Sprintf("The rules don't parse (%v). Edit again?", perr)) {
				return fmt.Errorf("invalid share rules: %w — nothing was saved", perr)
			}
			continue
		}
		res, err := setRemoteShareRules(ctx, string(data), doc.Version, false)
		if err != nil {
			if strings.Contains(err.Error(), staging.ErrRulesConflict.Error()) {
				return fmt.Errorf("the share rules changed on the server while you were editing; nothing was saved — run the edit again")
			}
			return err
		}
		mirrorRules(string(data))
		for _, w := range res.Warnings {
			fmt.Fprintf(os.Stderr, "warning: %s\n", w)
		}
		fmt.Println("Saved your share rules on the server.")
		return nil
	}
}

// confirm asks a yes/no question on the terminal; no on anything but y.
var confirm = func(question string) bool {
	fmt.Printf("%s [y/N] ", question)
	var answer string
	fmt.Scanln(&answer)
	return strings.EqualFold(strings.TrimSpace(answer), "y")
}

// --- Moving the workspace to the server ---

// shareMoveState records, per remote URL, that this machine's sharing
// workspace was moved to that server.
type shareMoveState struct {
	Moved map[string]time.Time `json:"moved"`
}

func shareMovePath() string {
	return filepath.Join(projects.GetShmemRoot(), "share-workspace.json")
}

func loadShareMoveState() shareMoveState {
	var st shareMoveState
	if data, err := os.ReadFile(shareMovePath()); err == nil {
		_ = json.Unmarshal(data, &st)
	}
	if st.Moved == nil {
		st.Moved = map[string]time.Time{}
	}
	return st
}

func saveShareMoveState(st shareMoveState) error {
	data, _ := json.MarshalIndent(st, "", "  ")
	return os.WriteFile(shareMovePath(), data, 0600)
}

// moveShareWorkspace moves this machine's sharing workspace to the
// default remote, once per server: its rules, if the user wrote any and
// the server's are still the starter rules, and its discards, so what
// the user turned down stays turned down. When both have the user's own
// rules the server's win, and the local file becomes a copy of them. Pending nominations stay behind: the server
// makes its own. notices go to out. A failed step leaves the move to be
// retried next time.
func moveShareWorkspace(ctx context.Context, out io.Writer) error {
	store, err := remotes.Load()
	if err != nil {
		return err
	}
	r, ok := store.DefaultRemote()
	if !ok {
		return nil
	}
	st := loadShareMoveState()
	if _, done := st.Moved[r.URL]; done {
		return nil
	}
	root := projects.GetShmemRoot()

	local, err := staging.ReadRules(root)
	if err != nil {
		return err
	}
	if local.Customized {
		res, err := setRemoteShareRules(ctx, local.Content, "", true)
		if err != nil {
			return err
		}
		if !res.Applied {
			server, err := remoteShareRules(ctx)
			if err != nil {
				return err
			}
			if server.Content != local.Content {
				backup := staging.RulesPath(root) + ".local"
				if err := os.WriteFile(backup, []byte(local.Content), 0600); err != nil {
					return err
				}
				mirrorRules(server.Content)
				fmt.Fprintf(out, "shmem: your share rules on %s differ from this machine's; the server's apply. This machine's are saved in %s. Edit the rules with: shmem share rules --edit\n", r.URL, backup)
			}
		} else {
			fmt.Fprintf(out, "shmem: moved your share rules to %s. Edit them with: shmem share rules --edit\n", r.URL)
		}
	}

	if err := moveDiscards(ctx, root); err != nil {
		return err
	}
	st.Moved[r.URL] = time.Now().UTC()
	return saveShareMoveState(st)
}

// moveDiscards sends this machine's discarded nominations to the server.
func moveDiscards(ctx context.Context, root string) error {
	if _, err := os.Stat(staging.Path(root)); err != nil {
		return nil // no staging store: nothing was ever discarded here
	}
	ib, err := staging.Open(root)
	if err != nil {
		return err
	}
	items, err := ib.List(staging.StatusDiscarded)
	ib.Close()
	if err != nil {
		return err
	}
	const batch = 200
	for len(items) > 0 {
		n := min(batch, len(items))
		if _, err := shareCallTool(ctx, "import_share_discards", map[string]any{"items": items[:n]}); err != nil {
			return err
		}
		items = items[n:]
	}
	return nil
}

// errNoServerSharing reports a server that doesn't offer sharing.
func errNoServerSharing(err error) bool {
	return err != nil && strings.Contains(err.Error(), "sharing is not enabled on this server")
}

// ensureShareWorkspaceMoved runs the move before a hosted sharing
// command, reporting failures without failing the command: the move is
// retried next time.
func ensureShareWorkspaceMoved(ctx context.Context) {
	if err := moveShareWorkspace(ctx, os.Stderr); err != nil && !errNoServerSharing(err) && !errors.Is(err, context.Canceled) {
		fmt.Fprintf(os.Stderr, "shmem: couldn't move your sharing setup to the server yet (%v); will retry\n", err)
	}
}
