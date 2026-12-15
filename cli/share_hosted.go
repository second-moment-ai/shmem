package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/second-moment-ai/shmem/internal/migrate"
	"io"
	"os"
	"strings"
	"time"

	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/remotes"
	"github.com/second-moment-ai/shmem/internal/shareclient"
	"github.com/second-moment-ai/shmem/internal/shares"
	"github.com/second-moment-ai/shmem/internal/staging"
)

// Hosted-mode sharing. With a remote, the sharing workspace (rules,
// nominations, the private ledger) lives on the server, in the account's
// root: sharing reaches nobody without a server, so the server is where
// one engine serves every client the account uses. The CLI reads and
// edits it through the server's sharing tools.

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

// showOrEditRemoteRules is `shmem share rules [--edit]` against the server.
func showOrEditRemoteRules(ctx context.Context, edit bool) error {
	if edit {
		return editRemoteShareRules(ctx)
	}
	doc, err := remoteShareRules(ctx)
	if err != nil {
		return err
	}
	mirrorRules(doc.Content)
	fmt.Printf("# share rules on the server (edit: shmem share rules --edit)\n\n%s", doc.Content)
	if cfg, err := staging.ParseRules([]byte(doc.Content)); err == nil {
		warnUnknownRuleTargets(ctx, cfg)
	}
	return nil
}

// serverKeepsNoRules reports a server that can't hold the account's
// rules: one with sharing off, or a release without the rules tools.
func serverKeepsNoRules(err error) bool {
	return errNoServerSharing(err) || isUnknownToolErr(err)
}

// mirrorRules keeps this machine's rules file a copy of the server's, so
// reading it locally shows what the server applies. Only once this
// machine's own rules have moved to the server: before that, the local
// file is the user's, and overwriting it would lose them.
func mirrorRules(content string) {
	if !shareWorkspaceMoved() {
		return
	}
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
	// RetryAfter holds off a move that failed, per remote URL, so a
	// server that can't take it isn't asked on every command.
	RetryAfter map[string]time.Time `json:"retry_after,omitempty"`
	// Carried records, per remote URL, that this machine's sharing
	// setting was carried over to the account (see carrySharing).
	Carried map[string]time.Time `json:"sharing_carried,omitempty"`
	// HistoryMoved records, per remote URL, that this machine's sharing
	// history has moved (see moveHistory). It is kept apart from Moved
	// because releases before the server ran sharing moved the rules
	// and went on nominating, discarding and sharing on this machine:
	// that history still has to move once this release takes over.
	HistoryMoved map[string]time.Time `json:"history_moved,omitempty"`
}

// moveRetry is how long a failed move waits before the next attempt.
const moveRetry = time.Hour

// shareWorkspaceMoved reports whether this machine's sharing workspace
// has moved to the default remote.
func shareWorkspaceMoved() bool {
	store, err := remotes.Load()
	if err != nil {
		return false
	}
	r, ok := store.DefaultRemote()
	if !ok {
		return false
	}
	_, moved := loadShareMoveState().Moved[r.URL]
	return moved
}

// shareMoveStateName names the record of which servers this machine's
// sharing workspace has moved to (see projects.ReadLocalState).
const shareMoveStateName = migrate.ShareWorkspaceState

func loadShareMoveState() shareMoveState {
	var st shareMoveState
	if data, ok := projects.ReadLocalState(shareMoveStateName); ok {
		_ = json.Unmarshal(data, &st)
	}
	if st.Moved == nil {
		st.Moved = map[string]time.Time{}
	}
	return st
}

func saveShareMoveState(st shareMoveState) error {
	data, _ := json.MarshalIndent(st, "", "  ")
	return projects.WriteLocalState(shareMoveStateName, data)
}

// moveShareWorkspace moves this machine's sharing workspace to the
// default remote, once per server: its rules, if the user wrote any and
// the server's are still the starter rules, and its sharing history
// (see moveHistory). When both have the user's own rules the server's
// win, and the local file becomes a copy of them. notices go to out. A
// failed step leaves the move to be retried next time.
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
	_, rulesMoved := st.Moved[r.URL]
	if _, done := st.HistoryMoved[r.URL]; done && rulesMoved {
		return carrySharing(ctx, r, out)
	}
	if time.Now().Before(st.RetryAfter[r.URL]) {
		return nil
	}
	if err := moveShareWorkspaceTo(ctx, r, rulesMoved, out); err != nil {
		st = loadShareMoveState()
		if st.RetryAfter == nil {
			st.RetryAfter = map[string]time.Time{}
		}
		st.RetryAfter[r.URL] = time.Now().Add(moveRetry).UTC()
		_ = saveShareMoveState(st)
		return err
	}
	st = loadShareMoveState()
	if st.HistoryMoved == nil {
		st.HistoryMoved = map[string]time.Time{}
	}
	if !rulesMoved {
		st.Moved[r.URL] = time.Now().UTC()
	}
	st.HistoryMoved[r.URL] = time.Now().UTC()
	delete(st.RetryAfter, r.URL)
	if err := saveShareMoveState(st); err != nil {
		return err
	}
	return carrySharing(ctx, r, out)
}

// carrySharing turns sharing on for the account on the server when it
// is on for this machine (SHMEM_SHARING), once per server, so upgrading
// doesn't silently stop the user's share rules. It runs after the rules
// have moved, so the first scan uses them. A setting the user already
// chose on the server stands (set_sharing's if_unset). A server that
// can't take it yet (sharing off there, or a release without if_unset)
// is asked again next time. `shmem share enable` / `disable` skip it:
// the user's choice settles the setting (see noCarry).
func carrySharing(ctx context.Context, r remotes.Remote, out io.Writer) error {
	if staging.SharingDisabled() || ctx.Value(noCarry{}) != nil {
		return nil
	}
	if _, done := loadShareMoveState().Carried[r.URL]; done {
		return nil
	}
	var res struct {
		Enabled bool `json:"enabled"`
		Changed bool `json:"changed"`
	}
	if _, err := shareTool(ctx, "set_sharing", map[string]any{"enabled": true, "if_unset": true}, &res); err != nil {
		if errNoServerSharing(err) || isUnknownToolErr(err) || isUnknownArgErr(err) {
			return nil
		}
		return err
	}
	if err := markSharingCarried(r.URL); err != nil {
		return err
	}
	shareclient.SetCachedSharing(res.Enabled)
	switch {
	case res.Changed:
		fmt.Fprintf(out, "shmem: sharing was on for this machine, so it is now on for your account on %s: the server runs your share rules over the facts you store, with its LLM provider. Turn it off with: shmem share disable\n", r.URL)
	case !res.Enabled:
		fmt.Fprintf(out, "shmem: sharing is off for your account on %s, as you set it there. Turn it on with: shmem share enable\n", r.URL)
	}
	return nil
}

// moveShareWorkspaceTo is moveShareWorkspace's one attempt. With
// rulesMoved, an earlier release already moved the rules, and only the
// history is left.
func moveShareWorkspaceTo(ctx context.Context, r remotes.Remote, rulesMoved bool, out io.Writer) error {
	root := projects.GetShmemRoot()
	if rulesMoved {
		return moveHistory(ctx, root)
	}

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
				// Backed up: the local file can become the server's copy.
				_, _ = staging.WriteRules(root, server.Content, local.Version)
				fmt.Fprintf(out, "shmem: your share rules on %s differ from this machine's; the server's apply. This machine's are saved in %s. Edit the rules with: shmem share rules --edit\n", r.URL, backup)
			}
		} else {
			fmt.Fprintf(out, "shmem: moved your share rules to %s. Edit them with: shmem share rules --edit\n", r.URL)
		}
	}

	return moveHistory(ctx, root)
}

// moveHistory sends the server this machine's sharing history: its
// discarded nominations, so what the user turned down stays turned
// down, the nominations still awaiting review, so no draft is lost, and
// its standing shares, so a span shared from here still
// retracts whole and its placements in other spaces are still found.
func moveHistory(ctx context.Context, root string) error {
	var discards, pending []staging.Item
	if staging.Exists(projects.LocationOf(root)) {
		ib, err := staging.Open(root)
		if err != nil {
			return err
		}
		discards, err = ib.List(staging.StatusDiscarded)
		if err == nil {
			pending, err = ib.List(staging.StatusStaged)
		}
		ib.Close()
		if err != nil {
			return err
		}
	}
	var standing []shares.Entry
	if shares.Exists(projects.LocationOf(root)) {
		ledger, err := shares.Open(root)
		if err != nil {
			return err
		}
		standing, err = ledger.ActiveShares()
		ledger.Close()
		if err != nil {
			return err
		}
	}
	const batch = 200
	for len(discards) > 0 || len(pending) > 0 || len(standing) > 0 {
		nd, np, ns := min(batch, len(discards)), min(batch, len(pending)), min(batch, len(standing))
		args := map[string]any{"discards": discards[:nd], "shares": standing[:ns]}
		if np > 0 {
			args["pending"] = pending[:np]
		}
		if _, err := shareCallTool(ctx, "import_share_history", args); err != nil {
			return err
		}
		discards, pending, standing = discards[nd:], pending[np:], standing[ns:]
	}
	return nil
}

// errNoServerSharing reports a server that doesn't offer sharing.
// noCarry is a context key: the move runs without carrying this
// machine's sharing setting over.
type noCarry struct{}

// markSharingCarried records that the account's sharing setting on the
// server at url is settled, so this machine's is not carried over.
func markSharingCarried(url string) error {
	st := loadShareMoveState()
	if st.Carried == nil {
		st.Carried = map[string]time.Time{}
	}
	st.Carried[url] = time.Now().UTC()
	return saveShareMoveState(st)
}

// isUnknownArgErr reports a server that rejected an argument its
// release doesn't know.
func isUnknownArgErr(err error) bool {
	return err != nil && strings.Contains(err.Error(), "unexpected additional properties")
}

func errNoServerSharing(err error) bool {
	return err != nil && strings.Contains(err.Error(), "sharing is not enabled on this server")
}

// ensureShareWorkspaceMoved runs the move before a hosted sharing
// command, reporting failures without failing the command: the move is
// retried next time.
func ensureShareWorkspaceMoved(ctx context.Context) {
	if err := moveShareWorkspace(ctx, os.Stderr); err != nil && !serverKeepsNoRules(err) && !errors.Is(err, context.Canceled) {
		fmt.Fprintf(os.Stderr, "shmem: couldn't move your sharing setup to the server yet (%v); will retry\n", err)
	}
}
