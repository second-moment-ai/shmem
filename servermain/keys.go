package servermain

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/second-moment-ai/shmem/serverauth/keysfile"
)

const keysUsage = `usage:
  shmem-mcp keys [list]                       list keys (never shows tokens)
  shmem-mcp keys create <user> [flags]        issue a key for <user>; prints the token once
      --agent NAME        agent the key identifies (optional)
      --data-root DIR     the user's data root (multi-user servers; omit to serve the server root)
      --label TEXT        a note for operators, such as "laptop" or "ci"
      --expires WHEN      a duration (90d, 12h) or a date (2027-03-01, RFC 3339)
  shmem-mcp keys rotate <id> [flags]          issue a replacement for key <id> and retire it
      --grace DURATION    keep the old key working this long (default: retire it now)
      --expires WHEN      expiry for the new key (default: the old key's
                          lifetime, counted from now)
  shmem-mcp keys revoke <id>                  stop key <id> working
  shmem-mcp keys migrate [--no-backup]        store every plaintext token in keys.json as a hash

Keys live in <root>/keys.json, stored as SHA-256 hashes. --root DIR
picks the root, and wins over SHMEM_ROOT. A server that found keys.json
when it started picks up changes within a few seconds; one started
before keys.json existed is not checking keys, and must be restarted.`

// runKeys is the keys subcommand: issue, list, rotate and revoke the
// bearer tokens in <root>/keys.json. Tokens go to out and nowhere else;
// notes for the operator go to note, so `shmem-mcp keys create` can be
// captured by a script.
func runKeys(out, note io.Writer, root string, args []string) error {
	args = withoutRootFlag(args)
	if len(args) == 0 {
		return listKeys(out, root)
	}
	cmd, rest := args[0], args[1:]
	switch cmd {
	case "list":
		if len(rest) != 0 {
			return errors.New(keysUsage)
		}
		return listKeys(out, root)
	case "create":
		return createKey(out, note, root, rest)
	case "rotate":
		return rotateKey(out, note, root, rest)
	case "revoke":
		return revokeKey(note, root, rest)
	case "migrate":
		return migrateKeys(note, root, rest)
	default:
		return errors.New(keysUsage)
	}
}

// withoutRootFlag drops --root (or -root, with its value as the next
// argument or after "="), which picks the server root and has already
// been applied (applyOperatorRoot), so it may appear anywhere, before
// the subcommand included.
func withoutRootFlag(args []string) []string {
	out := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			return append(out, args[i:]...)
		}
		switch {
		case a == "--root" || a == "-root":
			i++ // and its value
		case strings.HasPrefix(a, "--root=") || strings.HasPrefix(a, "-root="):
		default:
			out = append(out, a)
		}
	}
	return out
}

// parseInterspersed parses flags that may come before or after the
// positional arguments (flag.Parse stops at the first positional), and
// returns the positionals.
func parseInterspersed(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		if fs.NArg() == 0 {
			return pos, nil
		}
		pos = append(pos, fs.Arg(0))
		args = fs.Args()[1:]
	}
}

func newKeysFlags(name string) *flag.FlagSet {
	fs := flag.NewFlagSet("shmem-mcp keys "+name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.Usage = func() {}
	return fs
}

func usageErr(err error) error {
	if errors.Is(err, flag.ErrHelp) {
		return errors.New(keysUsage)
	}
	return fmt.Errorf("%v\n\n%s", err, keysUsage)
}

// parseExpiry reads --expires: a duration from now (Go syntax, plus a
// "d" suffix for days), a date (midnight UTC), or an RFC 3339 time.
func parseExpiry(s string, now time.Time) (*time.Time, error) {
	if s == "" {
		return nil, nil
	}
	var t time.Time
	if d, err := parseDuration(s); err == nil {
		if d <= 0 {
			return nil, fmt.Errorf("--expires %s: must be in the future", s)
		}
		t = now.Add(d)
	} else if v, err := time.Parse(time.RFC3339, s); err == nil {
		t = v
	} else if v, err := time.Parse("2006-01-02", s); err == nil {
		t = v
	} else {
		return nil, fmt.Errorf("--expires %q: want a duration (90d, 12h) or a date (2027-03-01)", s)
	}
	if !t.After(now) {
		return nil, fmt.Errorf("--expires %s is not in the future", s)
	}
	t = t.UTC().Truncate(time.Second)
	return &t, nil
}

// parseDuration is time.ParseDuration plus whole days ("90d").
func parseDuration(s string) (time.Duration, error) {
	if days, ok := strings.CutSuffix(s, "d"); ok {
		n, err := strconv.Atoi(days)
		if err != nil {
			return 0, fmt.Errorf("bad duration %q", s)
		}
		return time.Duration(n) * 24 * time.Hour, nil
	}
	return time.ParseDuration(s)
}

// keysNow is the clock for key timestamps; tests replace it.
var keysNow = func() time.Time { return time.Now().UTC().Truncate(time.Second) }

func keysPath(root string) string { return filepath.Join(root, "keys.json") }

// loadKeysForEdit reads keys.json for a change, checking first that
// this process runs as the server's user (otherwise the rewritten file
// would belong to someone else and the server could no longer read
// it). A missing file is an empty one when create says so.
func loadKeysForEdit(root string, allowMissing bool) (*keysfile.File, fileStamp, error) {
	if allowMissing {
		if err := os.MkdirAll(root, 0o700); err != nil {
			return nil, fileStamp{}, fmt.Errorf("create server root: %w", err)
		}
	}
	if err := sameOwner(root); err != nil {
		return nil, fileStamp{}, err
	}
	path := keysPath(root)
	stamp, err := stampOf(path)
	if err != nil {
		return nil, fileStamp{}, err
	}
	f, err := keysfile.Load(path)
	if err != nil {
		return nil, fileStamp{}, err
	}
	if f == nil {
		if !allowMissing {
			return nil, fileStamp{}, fmt.Errorf("%s does not exist; issue a key with `shmem-mcp keys create <user>`", path)
		}
		f = &keysfile.File{}
	}
	if f.HashedKeys == nil {
		f.HashedKeys = map[string]keysfile.HashedEntry{}
	}
	return f, stamp, nil
}

// fileStamp identifies the version of keys.json a change was made
// against, so a second editor's write isn't silently overwritten.
type fileStamp struct {
	exists bool
	mod    time.Time
	size   int64
}

func stampOf(path string) (fileStamp, error) {
	fi, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return fileStamp{}, nil
	}
	if err != nil {
		return fileStamp{}, err
	}
	return fileStamp{exists: true, mod: fi.ModTime(), size: fi.Size()}, nil
}

func saveKeys(root string, f *keysfile.File, read fileStamp) error {
	path := keysPath(root)
	now, err := stampOf(path)
	if err != nil {
		return err
	}
	if now != read {
		return fmt.Errorf("%s changed while this command ran; nothing was written, run it again", path)
	}
	return keysfile.Save(path, f)
}

// wroteNote names the file a command changed, so an operator whose root
// isn't the one they meant finds out.
func wroteNote(note io.Writer, root string) {
	path := keysPath(root)
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	fmt.Fprintf(note, "Wrote %s.\n", path)
}

func newHashedKey(f *keysfile.File, e keysfile.HashedEntry) (id, token string, err error) {
	if token, err = keysfile.NewToken(); err != nil {
		return "", "", err
	}
	if id, err = keysfile.FreshID(f); err != nil {
		return "", "", err
	}
	created := keysNow()
	e.SHA256 = keysfile.HashToken(token)
	e.Created = &created
	f.HashedKeys[id] = e
	return id, token, nil
}

func createKey(out, note io.Writer, root string, args []string) error {
	fs := newKeysFlags("create")
	agent := fs.String("agent", "", "")
	dataRoot := fs.String("data-root", "", "")
	label := fs.String("label", "", "")
	expires := fs.String("expires", "", "")
	pos, err := parseInterspersed(fs, args)
	if err != nil {
		return usageErr(err)
	}
	if len(pos) != 1 || strings.TrimSpace(pos[0]) == "" {
		return errors.New(keysUsage)
	}
	exp, err := parseExpiry(*expires, keysNow())
	if err != nil {
		return err
	}
	f, stamp, err := loadKeysForEdit(root, true)
	if err != nil {
		return err
	}
	id, token, err := newHashedKey(f, keysfile.HashedEntry{
		User: pos[0], Agent: *agent, Root: *dataRoot, Label: *label, Expires: exp,
	})
	if err != nil {
		return err
	}
	if err := saveKeys(root, f, stamp); err != nil {
		return err
	}
	fmt.Fprintf(note, "Created key %s for %s%s. The token below is shown only this once; keys.json stores only its hash.\n", id, pos[0], expiryNote(exp))
	wroteNote(note, root)
	if !stamp.exists {
		fmt.Fprintln(note, "keys.json is new: a server already running on this root is not checking keys. Restart it to start enforcing them.")
	}
	fmt.Fprintln(out, token)
	return nil
}

func expiryNote(exp *time.Time) string {
	if exp == nil {
		return ""
	}
	return ", expiring " + exp.Format(time.RFC3339)
}

func rotateKey(out, note io.Writer, root string, args []string) error {
	fs := newKeysFlags("rotate")
	grace := fs.String("grace", "", "")
	expires := fs.String("expires", "", "")
	pos, err := parseInterspersed(fs, args)
	if err != nil {
		return usageErr(err)
	}
	if len(pos) != 1 {
		return errors.New(keysUsage)
	}
	now := keysNow()
	var graceDur time.Duration
	if *grace != "" {
		if graceDur, err = parseDuration(*grace); err != nil || graceDur < 0 {
			return fmt.Errorf("--grace %q: want a duration such as 24h or 7d", *grace)
		}
	}
	exp, err := parseExpiry(*expires, now)
	if err != nil {
		return err
	}
	f, stamp, err := loadKeysForEdit(root, false)
	if err != nil {
		return err
	}
	oldID := pos[0]
	old, ok := f.HashedKeys[oldID]
	if !ok {
		return unknownKey(f, oldID)
	}
	if !old.Active(now) {
		return fmt.Errorf("key %s is already revoked or expired; issue a new one with `shmem-mcp keys create %s`", oldID, old.User)
	}
	if exp == nil {
		exp = carriedExpiry(old, now)
	}
	newID, token, err := newHashedKey(f, keysfile.HashedEntry{
		User: old.User, Agent: old.Agent, Root: old.Root, Label: old.Label, Expires: exp,
	})
	if err != nil {
		return err
	}
	var retired string
	if graceDur > 0 {
		until := now.Add(graceDur)
		if old.Expires == nil || until.Before(*old.Expires) {
			old.Expires = &until
		}
		retired = "keeps working until " + old.Expires.Format(time.RFC3339)
	} else {
		old.Revoked = &now
		retired = "is revoked"
	}
	f.HashedKeys[oldID] = old
	if err := saveKeys(root, f, stamp); err != nil {
		return err
	}
	fmt.Fprintf(note, "Rotated %s: new key %s for %s%s; %s %s. The token below is shown only this once.\n", oldID, newID, old.User, expiryNote(exp), oldID, retired)
	wroteNote(note, root)
	fmt.Fprintln(out, token)
	return nil
}

// carriedExpiry is the expiry a rotated key gets when --expires isn't
// given: the old key's lifetime, counted from now, so routine rotation
// doesn't turn an expiring key into one that never expires. Without a
// creation time to measure the lifetime from, the old expiry itself.
func carriedExpiry(old keysfile.HashedEntry, now time.Time) *time.Time {
	if old.Expires == nil {
		return nil
	}
	if old.Created != nil {
		if life := old.Expires.Sub(*old.Created); life > 0 {
			t := now.Add(life).UTC().Truncate(time.Second)
			return &t
		}
	}
	t := *old.Expires
	return &t
}

func revokeKey(note io.Writer, root string, args []string) error {
	fs := newKeysFlags("revoke")
	pos, err := parseInterspersed(fs, args)
	if err != nil {
		return usageErr(err)
	}
	if len(pos) != 1 {
		return errors.New(keysUsage)
	}
	f, stamp, err := loadKeysForEdit(root, false)
	if err != nil {
		return err
	}
	id := pos[0]
	e, ok := f.HashedKeys[id]
	if !ok {
		return unknownKey(f, id)
	}
	if e.Revoked != nil {
		return fmt.Errorf("key %s was already revoked at %s", id, e.Revoked.Format(time.RFC3339))
	}
	now := keysNow()
	e.Revoked = &now
	f.HashedKeys[id] = e
	if err := saveKeys(root, f, stamp); err != nil {
		return err
	}
	fmt.Fprintf(note, "Revoked key %s (%s). A running server stops accepting it within a few seconds.\n", id, e.User)
	wroteNote(note, root)
	return nil
}

func unknownKey(f *keysfile.File, id string) error {
	if len(f.Keys) > 0 {
		return fmt.Errorf("no key %q in keys.json. Plaintext keys have no id until `shmem-mcp keys migrate` stores them as hashes; see `shmem-mcp keys list`", id)
	}
	return fmt.Errorf("no key %q in keys.json; see `shmem-mcp keys list`", id)
}

func migrateKeys(note io.Writer, root string, args []string) error {
	fs := newKeysFlags("migrate")
	noBackup := fs.Bool("no-backup", false, "")
	pos, err := parseInterspersed(fs, args)
	if err != nil {
		return usageErr(err)
	}
	if len(pos) != 0 {
		return errors.New(keysUsage)
	}
	f, stamp, err := loadKeysForEdit(root, false)
	if err != nil {
		return err
	}
	if len(f.Keys) == 0 {
		fmt.Fprintln(note, "keys.json has no plaintext keys; nothing to migrate.")
		return nil
	}
	path := keysPath(root)
	backup := ""
	if !*noBackup {
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		backup = fmt.Sprintf("%s.plaintext-%s.bak", path, keysNow().Format("20060102T150405Z"))
		if err := writeNew(backup, data); err != nil {
			return fmt.Errorf("back up keys.json: %w", err)
		}
	}
	tokens := make([]string, 0, len(f.Keys))
	for tok := range f.Keys {
		tokens = append(tokens, tok)
	}
	sort.Strings(tokens) // deterministic id assignment order
	now := keysNow()
	migratedIDs := make(map[string]string, len(tokens))
	for _, tok := range tokens {
		e := f.Keys[tok]
		id, err := keysfile.FreshID(f)
		if err != nil {
			return err
		}
		migratedIDs[tok] = id
		f.HashedKeys[id] = keysfile.HashedEntry{
			SHA256: keysfile.HashToken(tok),
			User:   e.User, Agent: e.Agent, Root: e.Root,
			Label:   "migrated from plaintext",
			Created: &now,
		}
	}
	n := len(f.Keys)
	f.Keys = nil
	if err := saveKeys(root, f, stamp); err != nil {
		if backup != "" {
			os.Remove(backup)
		}
		return err
	}
	fmt.Fprintf(note, "Stored %d plaintext key(s) as hashes. Existing tokens keep working unchanged.\n", n)
	wroteNote(note, root)
	for _, tok := range tokens {
		if !keysfile.Generated(tok) {
			e := f.HashedKeys[migratedIDs[tok]]
			fmt.Fprintf(note, "Warning: key %s (%s) was not issued by `shmem-mcp keys`, so it may be guessable, and its hash in keys.json can be cracked offline. Replace it with `shmem-mcp keys rotate %s`.\n", migratedIDs[tok], e.User, migratedIDs[tok])
		}
	}
	if backup != "" {
		fmt.Fprintf(note, "The previous file is at %s. It still holds the plaintext tokens: delete it once the server is working.\n", backup)
	}
	return nil
}

// writeNew writes data to a file that must not exist yet, mode 0600.
func writeNew(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

func listKeys(w io.Writer, root string) error {
	path := keysPath(root)
	f, err := keysfile.Load(path)
	if err != nil {
		return err
	}
	if f == nil {
		fmt.Fprintf(w, "No keys: %s does not exist. Issue one with `shmem-mcp keys create <user>`.\n", path)
		return nil
	}
	now := time.Now()
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tUSER\tAGENT\tLABEL\tCREATED\tEXPIRES\tSTATUS")
	ids := make([]string, 0, len(f.HashedKeys))
	for id := range f.HashedKeys {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool {
		a, b := f.HashedKeys[ids[i]], f.HashedKeys[ids[j]]
		if a.User != b.User {
			return a.User < b.User
		}
		return ids[i] < ids[j]
	})
	for _, id := range ids {
		e := f.HashedKeys[id]
		status := "active"
		switch {
		case e.Revoked != nil:
			status = "revoked " + e.Revoked.Format(time.RFC3339)
		case e.Expires != nil && !now.Before(*e.Expires):
			status = "expired"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", id, e.User, dash(e.Agent), dash(e.Label), fmtTime(e.Created), fmtTime(e.Expires), status)
	}
	legacy := make([]keysfile.Entry, 0, len(f.Keys))
	for _, e := range f.Keys {
		legacy = append(legacy, e)
	}
	sort.Slice(legacy, func(i, j int) bool { return legacy[i].User < legacy[j].User })
	for _, e := range legacy {
		fmt.Fprintf(tw, "-\t%s\t%s\t-\t-\t-\tplaintext\n", e.User, dash(e.Agent))
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	if len(legacy) > 0 {
		fmt.Fprintln(w, "\nPlaintext keys work, but anyone who can read keys.json can use them. Run `shmem-mcp keys migrate` to store them as hashes.")
	}
	return nil
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func fmtTime(t *time.Time) string {
	if t == nil {
		return "-"
	}
	return t.UTC().Format(time.RFC3339)
}
