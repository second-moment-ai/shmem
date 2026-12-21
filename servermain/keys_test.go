package servermain

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/serverauth"
	"github.com/second-moment-ai/shmem/serverauth/keysfile"
)

// keysCmd runs `shmem-mcp keys args...` against root and returns
// stdout (tokens only) and stderr (operator notes).
func keysCmd(t *testing.T, root string, args ...string) (string, string, error) {
	t.Helper()
	var out, note bytes.Buffer
	err := runKeys(&out, &note, root, args)
	return out.String(), note.String(), err
}

func mustKeys(t *testing.T, root string, args ...string) (string, string) {
	t.Helper()
	out, note, err := keysCmd(t, root, args...)
	if err != nil {
		t.Fatalf("keys %v: %v", args, err)
	}
	return out, note
}

var keyIDRe = regexp.MustCompile(`k_[0-9a-f]{12}`)

func verifier(t *testing.T, root string) *keysfile.Registry {
	t.Helper()
	r, err := keysfile.New(filepath.Join(root, "keys.json"))
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func works(t *testing.T, root, token string) bool {
	t.Helper()
	_, err := verifier(t, root).Verify(context.Background(), token)
	if err != nil && !errors.Is(err, serverauth.ErrInvalidToken) {
		t.Fatal(err)
	}
	return err == nil
}

func TestKeysCreate(t *testing.T) {
	root := filepath.Join(t.TempDir(), "fresh") // create makes the root and file
	out, note := mustKeys(t, root, "create", "alice", "--agent", "claude-code", "--data-root", "/data/alice", "--label", "laptop", "--expires", "30d")
	token := strings.TrimSpace(out)
	if !strings.HasPrefix(token, "shmem_") || strings.Contains(out, "\n\n") {
		t.Fatalf("stdout should be just the token, got %q", out)
	}
	if strings.Contains(note, token) {
		t.Error("token printed to the notes stream too")
	}
	id := keyIDRe.FindString(note)
	if id == "" {
		t.Fatalf("no key id in %q", note)
	}

	data, err := os.ReadFile(filepath.Join(root, "keys.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), token) {
		t.Fatal("keys.json contains the token")
	}
	if !strings.Contains(string(data), keysfile.HashToken(token)) {
		t.Fatal("keys.json lacks the token's hash")
	}
	fi, _ := os.Stat(filepath.Join(root, "keys.json"))
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("keys.json mode %o, want 600", fi.Mode().Perm())
	}

	id2, err := verifier(t, root).Verify(context.Background(), token)
	if err != nil {
		t.Fatal(err)
	}
	if id2 != (serverauth.Identity{User: "alice", Agent: "claude-code", Root: "/data/alice"}) {
		t.Errorf("identity = %+v", id2)
	}
	f, _ := keysfile.Load(filepath.Join(root, "keys.json"))
	e := f.HashedKeys[id]
	if e.Label != "laptop" || e.Created == nil || e.Expires == nil {
		t.Errorf("entry = %+v", e)
	}
	if d := time.Until(*e.Expires); d < 29*24*time.Hour || d > 31*24*time.Hour {
		t.Errorf("expires in %s, want ~30d", d)
	}
}

func TestKeysCreateRejectsBadInput(t *testing.T) {
	root := t.TempDir()
	for _, args := range [][]string{
		{"create"},
		{"create", "a", "b"},
		{"create", "a", "--expires", "-1h"},
		{"create", "a", "--expires", "2001-01-01"},
		{"create", "a", "--expires", "soon"},
		{"create", "a", "--bogus"},
		{"frobnicate"},
	} {
		if _, _, err := keysCmd(t, root, args...); err == nil {
			t.Errorf("keys %v: want an error", args)
		}
	}
	if _, err := os.Stat(filepath.Join(root, "keys.json")); err == nil {
		t.Error("a failed create wrote keys.json")
	}
}

func TestKeysList(t *testing.T) {
	root := t.TempDir()
	out, _, err := keysCmd(t, root, "list")
	if err != nil || !strings.Contains(out, "No keys") {
		t.Fatalf("list with no file = (%q, %v)", out, err)
	}
	tok, _ := mustKeys(t, root, "create", "alice", "--label", "laptop")
	_, note := mustKeys(t, root, "create", "bob")
	mustKeys(t, root, "revoke", keyIDRe.FindString(note))
	// A plaintext entry alongside: listed, flagged, never printed.
	f, _ := keysfile.Load(filepath.Join(root, "keys.json"))
	f.Keys = map[string]keysfile.Entry{"sk-legacy-secret": {User: "carol"}}
	if err := keysfile.Save(filepath.Join(root, "keys.json"), f); err != nil {
		t.Fatal(err)
	}

	out, _ = mustKeys(t, root)
	for _, want := range []string{`ID\s+USER\s+AGENT\s+LABEL\s+CREATED\s+EXPIRES\s+STATUS`, `k_\w+\s+alice\s+-\s+laptop\s+\S+\s+-\s+active`, `bob.*revoked`, `-\s+carol.*plaintext`, `keys migrate`} {
		if !regexp.MustCompile(want).MatchString(out) {
			t.Errorf("list missing %q:\n%s", want, out)
		}
	}
	for _, secret := range []string{strings.TrimSpace(tok), "sk-legacy-secret", keysfile.HashToken(strings.TrimSpace(tok))} {
		if strings.Contains(out, secret) {
			t.Errorf("list shows a secret or hash %q", secret)
		}
	}
}

func TestKeysRotate(t *testing.T) {
	root := t.TempDir()
	out, note := mustKeys(t, root, "create", "alice", "--data-root", "/data/alice", "--label", "ci")
	oldTok, oldID := strings.TrimSpace(out), keyIDRe.FindString(note)

	out, note = mustKeys(t, root, "rotate", oldID)
	newTok := strings.TrimSpace(out)
	if newTok == oldTok || !strings.HasPrefix(newTok, "shmem_") {
		t.Fatalf("rotate printed %q", out)
	}
	if works(t, root, oldTok) {
		t.Error("old token still works after rotate without grace")
	}
	if !works(t, root, newTok) {
		t.Error("new token doesn't work")
	}
	f, _ := keysfile.Load(filepath.Join(root, "keys.json"))
	var newID string
	for _, id := range keyIDRe.FindAllString(note, -1) {
		if id != oldID {
			newID = id
		}
	}
	if e := f.HashedKeys[newID]; e.User != "alice" || e.Root != "/data/alice" || e.Label != "ci" {
		t.Errorf("new entry %s = %+v, want alice's identity and label copied", newID, e)
	}
	if f.HashedKeys[oldID].Revoked == nil {
		t.Error("old entry not marked revoked")
	}

	// Rotating a retired key is refused.
	if _, _, err := keysCmd(t, root, "rotate", oldID); err == nil {
		t.Error("rotating a revoked key: want an error")
	}
	if _, _, err := keysCmd(t, root, "rotate", "k_000000000000"); err == nil {
		t.Error("rotating an unknown key: want an error")
	}
}

func TestKeysRotateGrace(t *testing.T) {
	root := t.TempDir()
	out, note := mustKeys(t, root, "create", "alice")
	oldTok, oldID := strings.TrimSpace(out), keyIDRe.FindString(note)
	out, _ = mustKeys(t, root, "rotate", oldID, "--grace", "1h")
	newTok := strings.TrimSpace(out)
	if !works(t, root, oldTok) || !works(t, root, newTok) {
		t.Fatal("during the grace period both tokens should work")
	}
	f, _ := keysfile.Load(filepath.Join(root, "keys.json"))
	old := f.HashedKeys[oldID]
	if old.Revoked != nil || old.Expires == nil {
		t.Fatalf("old entry = %+v, want an expiry and no revocation", old)
	}
	if d := time.Until(*old.Expires); d < 59*time.Minute || d > 61*time.Minute {
		t.Errorf("old key expires in %s, want ~1h", d)
	}

	// Expiry is enforced at verification (see keysfile's
	// TestHashedKeysVerify), so the old key stops on its own.
}

func TestKeysRevoke(t *testing.T) {
	root := t.TempDir()
	out, note := mustKeys(t, root, "create", "alice")
	tok, id := strings.TrimSpace(out), keyIDRe.FindString(note)
	if !works(t, root, tok) {
		t.Fatal("new key doesn't work")
	}
	// Revoking the only key still reloads on a running server.
	reg := verifier(t, root)
	mustKeys(t, root, "revoke", id)
	if err := reg.Reload(); err != nil {
		t.Fatalf("reload after revoking the last key: %v", err)
	}
	if _, ok := reg.Lookup(tok); ok {
		t.Error("revoked token still works on the running registry")
	}
	if _, _, err := keysCmd(t, root, "revoke", id); err == nil {
		t.Error("revoking twice: want an error")
	}
	if _, _, err := keysCmd(t, root, "revoke", "k_nope"); err == nil {
		t.Error("revoking an unknown id: want an error")
	}
	if _, _, err := keysCmd(t, t.TempDir(), "revoke", id); err == nil {
		t.Error("revoke with no keys.json: want an error")
	}
}

func TestKeysMigrate(t *testing.T) {
	root := t.TempDir()
	writeKeys(t, root, map[string]keysfile.Entry{
		"sk-alice": {User: "alice", Agent: "cc", Root: "/data/alice"},
		"sk-bob":   {User: "bob"},
	})
	_, note := mustKeys(t, root, "migrate")
	if !strings.Contains(note, "2 plaintext") {
		t.Errorf("note = %q", note)
	}
	data, _ := os.ReadFile(filepath.Join(root, "keys.json"))
	for _, tok := range []string{"sk-alice", "sk-bob"} {
		if strings.Contains(string(data), tok) {
			t.Errorf("keys.json still holds %s:\n%s", tok, data)
		}
		if !works(t, root, tok) {
			t.Errorf("%s stopped working after migrate", tok)
		}
	}
	id, _ := verifier(t, root).Verify(context.Background(), "sk-alice")
	if id != (serverauth.Identity{User: "alice", Agent: "cc", Root: "/data/alice"}) {
		t.Errorf("identity after migrate = %+v", id)
	}

	backups, _ := filepath.Glob(filepath.Join(root, "keys.json.plaintext-*.bak"))
	if len(backups) != 1 {
		t.Fatalf("backups = %v, want one", backups)
	}
	if b, _ := os.ReadFile(backups[0]); !strings.Contains(string(b), "sk-alice") {
		t.Error("backup lacks the original contents")
	}
	if fi, _ := os.Stat(backups[0]); fi.Mode().Perm() != 0o600 {
		t.Errorf("backup mode %o, want 600", fi.Mode().Perm())
	}
	if !strings.Contains(note, backups[0]) {
		t.Errorf("note doesn't name the backup: %q", note)
	}

	// Migrated keys can then be rotated and revoked by id.
	out, _ := mustKeys(t, root)
	ids := keyIDRe.FindAllString(out, -1)
	if len(ids) != 2 || strings.Contains(out, "plaintext\n") {
		t.Fatalf("list after migrate:\n%s", out)
	}

	// Running it again is a no-op.
	_, note = mustKeys(t, root, "migrate")
	if !strings.Contains(note, "nothing to migrate") {
		t.Errorf("second migrate note = %q", note)
	}
}

func TestKeysMigrateNoBackup(t *testing.T) {
	root := t.TempDir()
	writeKeys(t, root, map[string]keysfile.Entry{"sk-x": {User: "x"}})
	mustKeys(t, root, "migrate", "--no-backup")
	if b, _ := filepath.Glob(filepath.Join(root, "*.bak")); len(b) != 0 {
		t.Errorf("--no-backup left %v", b)
	}
	if !works(t, root, "sk-x") {
		t.Error("migrated key doesn't work")
	}
}

// Commands that change keys.json leave plaintext entries alone, so a
// create on an unmigrated server doesn't break the keys already in use.
func TestKeysCreateKeepsPlaintext(t *testing.T) {
	root := t.TempDir()
	writeKeys(t, root, map[string]keysfile.Entry{"sk-old": {User: "old"}})
	out, _ := mustKeys(t, root, "create", "new")
	if !works(t, root, "sk-old") || !works(t, root, strings.TrimSpace(out)) {
		t.Error("both the plaintext and the new key should work")
	}
}

func TestKeysConcurrentEditRefused(t *testing.T) {
	root := t.TempDir()
	mustKeys(t, root, "create", "a")
	f, stamp, err := loadKeysForEdit(root, false)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(10 * time.Millisecond)
	mustKeys(t, root, "create", "b") // another editor
	if err := saveKeys(root, f, stamp); err == nil {
		t.Error("save over a file changed since it was read: want an error")
	}
}

// --root (already applied as the server root before runKeys) may come
// before or after the subcommand.
func TestKeysRootFlagAnywhere(t *testing.T) {
	root := t.TempDir()
	mustKeys(t, root, "create", "a")
	for _, args := range [][]string{
		{"--root", "/elsewhere"},
		{"--root=/elsewhere", "list"},
		{"list", "-root", "/elsewhere"},
	} {
		out, _ := mustKeys(t, root, args...)
		if !strings.Contains(out, "ID") {
			t.Errorf("keys %v: %q", args, out)
		}
	}
	out, _ := mustKeys(t, root, "--root", "/x", "create", "b", "--root", "/x")
	if !strings.HasPrefix(out, "shmem_") {
		t.Errorf("create with --root around it printed %q", out)
	}
}

// create names the file it wrote, and when it made keys.json, warns that
// a server already running on the root isn't checking keys until it is
// restarted (the server looks for keys.json only at startup).
func TestKeysCreateNotes(t *testing.T) {
	root := t.TempDir()
	path, _ := filepath.Abs(filepath.Join(root, "keys.json"))
	_, note := mustKeys(t, root, "create", "a")
	if !strings.Contains(note, "Wrote "+path) {
		t.Errorf("first create doesn't name %s: %q", path, note)
	}
	if !strings.Contains(note, "Restart") {
		t.Errorf("first create doesn't say to restart a running server: %q", note)
	}
	_, note = mustKeys(t, root, "create", "b")
	if strings.Contains(note, "Restart") {
		t.Errorf("create into an existing keys.json says to restart: %q", note)
	}
	_, note = mustKeys(t, root, "rotate", keyIDRe.FindString(note))
	if !strings.Contains(note, "Wrote "+path) {
		t.Errorf("rotate doesn't name %s: %q", path, note)
	}
	_, note = mustKeys(t, root, "revoke", keyIDRe.FindAllString(note, -1)[1])
	if !strings.Contains(note, "Wrote "+path) {
		t.Errorf("revoke doesn't name %s: %q", path, note)
	}
}

// Without --expires, a rotated key keeps the old key's lifetime, counted
// from the rotation; --expires overrides it.
func TestKeysRotateKeepsLifetime(t *testing.T) {
	t0 := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	clock := t0
	defer func(f func() time.Time) { keysNow = f }(keysNow)
	keysNow = func() time.Time { return clock }

	root := t.TempDir()
	_, note := mustKeys(t, root, "create", "alice", "--expires", "30d")
	id := keyIDRe.FindString(note)

	clock = t0.Add(10 * 24 * time.Hour)
	_, note = mustKeys(t, root, "rotate", id)
	newID := keyIDRe.FindAllString(note, -1)[1]
	f, _ := keysfile.Load(filepath.Join(root, "keys.json"))
	if e := f.HashedKeys[newID]; e.Expires == nil || !e.Expires.Equal(clock.Add(30*24*time.Hour)) {
		t.Errorf("rotated key expires %v, want %v", e.Expires, clock.Add(30*24*time.Hour))
	}

	_, note = mustKeys(t, root, "rotate", newID, "--expires", "5d")
	newer := keyIDRe.FindAllString(note, -1)[1]
	f, _ = keysfile.Load(filepath.Join(root, "keys.json"))
	if e := f.HashedKeys[newer]; e.Expires == nil || !e.Expires.Equal(clock.Add(5*24*time.Hour)) {
		t.Errorf("--expires 5d: rotated key expires %v", e.Expires)
	}

	// A hand-written entry with an expiry but no creation time keeps
	// that expiry; one without an expiry still gets none.
	exp := t0.Add(100 * 24 * time.Hour)
	f.HashedKeys["k_aaaaaaaaaaaa"] = keysfile.HashedEntry{SHA256: keysfile.HashToken("x"), User: "bob", Expires: &exp}
	f.HashedKeys["k_bbbbbbbbbbbb"] = keysfile.HashedEntry{SHA256: keysfile.HashToken("y"), User: "carol"}
	if err := keysfile.Save(filepath.Join(root, "keys.json"), f); err != nil {
		t.Fatal(err)
	}
	for old, want := range map[string]*time.Time{"k_aaaaaaaaaaaa": &exp, "k_bbbbbbbbbbbb": nil} {
		_, note = mustKeys(t, root, "rotate", old)
		got := keyIDRe.FindAllString(note, -1)[1]
		f, _ = keysfile.Load(filepath.Join(root, "keys.json"))
		e := f.HashedKeys[got]
		if (want == nil) != (e.Expires == nil) || (want != nil && !e.Expires.Equal(*want)) {
			t.Errorf("rotate %s: new key expires %v, want %v", old, e.Expires, want)
		}
	}
}

// migrate flags every token `shmem-mcp keys` didn't issue: its hash is
// only as hard to crack as the token is to guess.
func TestKeysMigrateFlagsHandPickedTokens(t *testing.T) {
	root := t.TempDir()
	good, err := keysfile.NewToken()
	if err != nil {
		t.Fatal(err)
	}
	writeKeys(t, root, map[string]keysfile.Entry{
		"sk-alice-abc123": {User: "alice"},
		good:              {User: "bob"},
	})
	_, note := mustKeys(t, root, "migrate", "--no-backup")
	f, _ := keysfile.Load(filepath.Join(root, "keys.json"))
	for id, e := range f.HashedKeys {
		warned := strings.Contains(note, "key "+id+" ("+e.User+")") && strings.Contains(note, "keys rotate "+id)
		if want := e.User == "alice"; warned != want {
			t.Errorf("%s (%s): warned = %v, want %v\n%s", id, e.User, warned, want, note)
		}
	}
}

// An explicit --root on keys or accounts wins over SHMEM_ROOT, with a
// note; ApplyRootFlag's rule (the variable wins) still holds elsewhere.
func TestApplyOperatorRoot(t *testing.T) {
	for _, c := range []struct {
		env    string
		args   []string
		want   string
		noted  bool
		failed bool
	}{
		{"/env", []string{"keys", "create", "a", "--root", "./keys"}, "./keys", true, false},
		{"/env", []string{"keys", "--root=/env/"}, "/env/", false, false},
		{"", []string{"keys", "-root", "/x"}, "/x", false, false},
		{"/env", []string{"accounts", "--root", "/x"}, "/x", true, false},
		{"/env", []string{"keys", "list"}, "/env", false, false},
		{"/env", []string{"--transport", "stdio", "--root", "/x"}, "/env", false, false},
		{"/env", []string{"keys", "--", "--root", "/x"}, "/env", false, false},
		{"/env", []string{"keys", "--root="}, "/env", false, true},
	} {
		t.Setenv("SHMEM_ROOT", c.env)
		var note bytes.Buffer
		err := applyOperatorRoot(c.args, &note)
		if (err != nil) != c.failed {
			t.Errorf("%v: err = %v", c.args, err)
		}
		if got := os.Getenv("SHMEM_ROOT"); got != c.want {
			t.Errorf("%v with SHMEM_ROOT=%q: SHMEM_ROOT = %q, want %q", c.args, c.env, got, c.want)
		}
		if noted := note.Len() > 0; noted != c.noted {
			t.Errorf("%v: note = %q", c.args, note.String())
		}
	}
}
