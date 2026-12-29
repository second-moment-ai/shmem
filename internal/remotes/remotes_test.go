package remotes

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
)

// withRoot points SHMEM_ROOT at a tempdir so each test gets its own
// remotes.json. Returned cleanup unsets the env var.
func withRoot(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("SHMEM_ROOT", dir)
	return dir
}

func TestLoad_MissingFileReturnsEmpty(t *testing.T) {
	withRoot(t)

	s, err := Load()
	if err != nil {
		t.Fatalf("Load on missing file: %v", err)
	}
	if len(s.Remotes) != 0 {
		t.Errorf("expected empty Remotes, got %d entries", len(s.Remotes))
	}
	if s.Default != "" {
		t.Errorf("expected empty Default, got %q", s.Default)
	}
}

func TestAdd_FirstBecomesDefault(t *testing.T) {
	withRoot(t)

	if err := Add("origin", "https://example.com/mcp", "tok-1"); err != nil {
		t.Fatalf("Add origin: %v", err)
	}

	s, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if s.Default != "origin" {
		t.Errorf("first remote should be default, got Default=%q", s.Default)
	}
	r, ok := s.Get("origin")
	if !ok {
		t.Fatal("Get(origin) returned false")
	}
	if r.URL != "https://example.com/mcp" || r.Token != "tok-1" {
		t.Errorf("round-tripped wrong values: %+v", r)
	}
	if r.AddedAt.IsZero() {
		t.Error("AddedAt should be populated")
	}
}

func TestAdd_SecondDoesNotChangeDefault(t *testing.T) {
	withRoot(t)

	if err := Add("origin", "https://a.example.com/mcp", "tok-a"); err != nil {
		t.Fatalf("Add origin: %v", err)
	}
	if err := Add("staging", "https://b.example.com/mcp", "tok-b"); err != nil {
		t.Fatalf("Add staging: %v", err)
	}

	s, _ := Load()
	if s.Default != "origin" {
		t.Errorf("Default should stay origin, got %q", s.Default)
	}
}

func TestAdd_DuplicateRejected(t *testing.T) {
	withRoot(t)

	if err := Add("origin", "https://x/mcp", "tok"); err != nil {
		t.Fatalf("first add: %v", err)
	}
	err := Add("origin", "https://y/mcp", "tok2")
	if !errors.Is(err, ErrAlreadyExists) {
		t.Errorf("duplicate add: expected ErrAlreadyExists, got %v", err)
	}
}

func TestAdd_RejectsInvalidInput(t *testing.T) {
	withRoot(t)

	cases := []struct {
		name, url, token string
		wantErr          error
	}{
		{"", "https://x/mcp", "tok", ErrInvalidName},
		{"UPPERCASE", "https://x/mcp", "tok", ErrInvalidName},
		{"has spaces", "https://x/mcp", "tok", ErrInvalidName},
		{"-leading-hyphen", "https://x/mcp", "tok", ErrInvalidName},
		{"origin", "", "tok", ErrInvalidURL},
		{"origin", "https://x/mcp", "", ErrInvalidToken},
	}
	for _, c := range cases {
		err := Add(c.name, c.url, c.token)
		if !errors.Is(err, c.wantErr) {
			t.Errorf("Add(%q, %q, %q): got %v, want %v", c.name, c.url, c.token, err, c.wantErr)
		}
	}
}

func TestRemove_PromotesNewDefault(t *testing.T) {
	withRoot(t)

	_ = Add("origin", "https://a/mcp", "tok-a")
	_ = Add("staging", "https://b/mcp", "tok-b")
	if err := Remove("origin"); err != nil {
		t.Fatalf("remove origin: %v", err)
	}

	s, _ := Load()
	if s.Default != "staging" {
		t.Errorf("after removing default, expected promotion to staging, got %q", s.Default)
	}
	if _, ok := s.Get("origin"); ok {
		t.Error("origin should be gone")
	}
}

func TestRemove_LastLeavesNoDefault(t *testing.T) {
	withRoot(t)

	_ = Add("origin", "https://a/mcp", "tok")
	if err := Remove("origin"); err != nil {
		t.Fatalf("remove: %v", err)
	}

	s, _ := Load()
	if s.Default != "" {
		t.Errorf("after removing only remote, Default should be empty, got %q", s.Default)
	}
	if _, ok := s.DefaultRemote(); ok {
		t.Error("DefaultRemote should return false")
	}
}

func TestSetDefault_Switches(t *testing.T) {
	withRoot(t)

	_ = Add("origin", "https://a/mcp", "tok-a")
	_ = Add("staging", "https://b/mcp", "tok-b")
	if err := SetDefault("staging"); err != nil {
		t.Fatalf("SetDefault: %v", err)
	}

	s, _ := Load()
	if s.Default != "staging" {
		t.Errorf("Default = %q, want staging", s.Default)
	}
}

func TestSetDefault_UnknownRejected(t *testing.T) {
	withRoot(t)
	_ = Add("origin", "https://a/mcp", "tok")
	if err := SetDefault("nope"); !errors.Is(err, ErrNotFound) {
		t.Errorf("SetDefault(nope): expected ErrNotFound, got %v", err)
	}
}

func TestSave_FilePerms(t *testing.T) {
	// Windows file modes don't map cleanly to Unix bits — skip.
	if runtime.GOOS == "windows" {
		t.Skip("Unix perms test")
	}
	withRoot(t)

	if err := Add("origin", "https://x/mcp", "tok"); err != nil {
		t.Fatalf("add: %v", err)
	}
	info, err := os.Stat(Path())
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if mode := info.Mode().Perm(); mode != 0600 {
		t.Errorf("file perms = %o, want 0600", mode)
	}
}

func TestList_StableOrder(t *testing.T) {
	withRoot(t)

	_ = Add("zulu", "https://z/mcp", "tok-z")
	_ = Add("alpha", "https://a/mcp", "tok-a")
	_ = Add("mike", "https://m/mcp", "tok-m")

	s, _ := Load()
	got := s.List()
	want := []string{"alpha", "mike", "zulu"}
	if len(got) != len(want) {
		t.Fatalf("List length: got %d, want %d", len(got), len(want))
	}
	for i, r := range got {
		if r.Name != want[i] {
			t.Errorf("List[%d] = %q, want %q", i, r.Name, want[i])
		}
	}
}

func TestGet_EmptyNameResolvesDefault(t *testing.T) {
	withRoot(t)

	_ = Add("origin", "https://x/mcp", "tok")
	s, _ := Load()
	r, ok := s.Get("")
	if !ok || r.Name != "origin" {
		t.Errorf("Get(\"\") should resolve default, got name=%q ok=%v", r.Name, ok)
	}
}

func TestRedactedToken(t *testing.T) {
	cases := []struct {
		token string
		want  string
	}{
		{"sk-alice-c8c8db21400cb502c10ee06b2a9254a6", "sk-alice…54a6"},
		{"short", "****"},
		{"123456789012", "****"}, // exactly 12 → still ****
	}
	for _, c := range cases {
		r := Remote{Token: c.token}
		if got := r.RedactedToken(); got != c.want {
			t.Errorf("RedactedToken(%q) = %q, want %q", c.token, got, c.want)
		}
	}
}

func TestConcurrentAdd_FlockSerializes(t *testing.T) {
	withRoot(t)

	// Hammer Add from N goroutines with unique names; nothing should
	// be lost (each succeeds) and the on-disk count matches.
	const n = 20
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			name := []rune{'r', '0' + rune(i/10), '0' + rune(i%10)}
			if err := Add(string(name), "https://x/mcp", "tok"); err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("concurrent add error: %v", err)
	}

	s, _ := Load()
	if len(s.Remotes) != n {
		t.Errorf("after %d concurrent adds, got %d remotes", n, len(s.Remotes))
	}
}

func TestPut_AddsThenReplaces(t *testing.T) {
	withRoot(t)
	if err := Put(Remote{Name: "origin", URL: "https://a.example.com/mcp", Token: "tok-1"}); err != nil {
		t.Fatal(err)
	}
	s, _ := Load()
	first, _ := s.Get("origin")
	if s.Default != "origin" || first.Token != "tok-1" || first.AddedAt.IsZero() {
		t.Fatalf("after first Put: default=%q remote=%+v", s.Default, first)
	}

	if err := Put(Remote{Name: "origin", URL: "https://b.example.com/mcp", Token: "tok-2"}); err != nil {
		t.Fatal(err)
	}
	s, _ = Load()
	r, _ := s.Get("origin")
	if r.URL != "https://b.example.com/mcp" || r.Token != "tok-2" {
		t.Errorf("Put did not replace: %+v", r)
	}
	if !r.AddedAt.Equal(first.AddedAt) {
		t.Errorf("AddedAt changed on replace: %v → %v", first.AddedAt, r.AddedAt)
	}

	// A second remote doesn't take over the default.
	if err := Put(Remote{Name: "backup", URL: "https://c.example.com/mcp", Token: "tok-3"}); err != nil {
		t.Fatal(err)
	}
	if s, _ := Load(); s.Default != "origin" {
		t.Errorf("default moved to %q", s.Default)
	}
	if err := Put(Remote{Name: "origin", URL: "", Token: "x"}); !errors.Is(err, ErrInvalidURL) {
		t.Errorf("empty URL: err = %v", err)
	}
	if err := Put(Remote{Name: "origin", URL: "https://x", Token: ""}); !errors.Is(err, ErrInvalidToken) {
		t.Errorf("empty token: err = %v", err)
	}
}

func TestSetToken_ReplacesInPlace(t *testing.T) {
	withRoot(t)
	if err := Add("origin", "https://example.com/mcp", "tok-1"); err != nil {
		t.Fatal(err)
	}
	if err := Add("backup", "https://backup.example.com/mcp", "tok-b"); err != nil {
		t.Fatal(err)
	}
	before, _ := mustLoad(t).Get("origin")
	if _, err := SetToken("origin", "tok-2"); err != nil {
		t.Fatalf("SetToken: %v", err)
	}
	s := mustLoad(t)
	r, _ := s.Get("origin")
	if r.Token != "tok-2" || r.URL != before.URL || !r.AddedAt.Equal(before.AddedAt) {
		t.Errorf("after SetToken: %+v (before %+v)", r, before)
	}
	if s.Default != "origin" {
		t.Errorf("default changed to %q", s.Default)
	}
	if b, _ := s.Get("backup"); b.Token != "tok-b" {
		t.Errorf("other remote touched: %+v", b)
	}
}

func TestSetToken_DropsSession(t *testing.T) {
	withRoot(t)
	if err := Put(Remote{Name: "origin", URL: "https://example.com/mcp", Token: "access", Session: &Session{RefreshToken: "r"}}); err != nil {
		t.Fatal(err)
	}
	prev, err := SetToken("origin", "sk_key")
	if err != nil {
		t.Fatal(err)
	}
	if prev.Session == nil || prev.Token != "access" {
		t.Errorf("prev = %+v, want the signed-in remote", prev)
	}
	r, _ := mustLoad(t).Get("origin")
	if r.Session != nil || r.Token != "sk_key" {
		t.Errorf("after SetToken: token %q session %+v", r.Token, r.Session)
	}
}

func TestSetToken_Errors(t *testing.T) {
	withRoot(t)
	if _, err := SetToken("origin", "tok"); !errors.Is(err, ErrNotFound) {
		t.Errorf("missing remote: %v", err)
	}
	if err := Add("origin", "https://example.com/mcp", "tok-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := SetToken("origin", ""); !errors.Is(err, ErrInvalidToken) {
		t.Errorf("empty token: %v", err)
	}
	if _, err := SetToken("Bad Name", "tok"); err == nil {
		t.Error("invalid name accepted")
	}
}

func mustLoad(t *testing.T) *Store {
	t.Helper()
	s, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// Every remote receives a bearer token, so plain http is refused except
// on a loopback host.
func TestCredentialsOnlyOverHTTPS(t *testing.T) {
	withRoot(t)
	t.Setenv("SHMEM_ALLOW_HTTP_REMOTE", "")
	for _, u := range []string{"http://shmem.example.com/mcp", "http://10.0.0.5:8080/mcp", "ftp://shmem.example.com/mcp"} {
		if err := Add("plain", u, "tok"); !errors.Is(err, ErrInvalidURL) {
			t.Errorf("Add(%q): got %v, want ErrInvalidURL", u, err)
		}
		if _, _, err := Swap(Remote{Name: "plain", URL: u, Token: "tok"}); !errors.Is(err, ErrInvalidURL) {
			t.Errorf("Swap(%q): got %v, want ErrInvalidURL", u, err)
		}
	}
	for i, u := range []string{"https://shmem.example.com/mcp", "http://127.0.0.1:8080/mcp", "http://localhost/mcp", "http://[::1]:9000/mcp"} {
		if err := Add(string(rune('a'+i))+"-ok", u, "tok"); err != nil {
			t.Errorf("Add(%q): %v", u, err)
		}
	}

	// A plain http remote saved before this check doesn't get a new token.
	s, _ := Load()
	s.Remotes["legacy"] = Remote{Name: "legacy", URL: "http://shmem.example.com/mcp", Token: "old"}
	if err := s.save(); err != nil {
		t.Fatal(err)
	}
	if _, err := SetToken("legacy", "new"); !errors.Is(err, ErrInvalidURL) {
		t.Errorf("SetToken on an http remote: got %v, want ErrInvalidURL", err)
	}
}

// An operator on a private network can opt in to plain http knowingly;
// other schemes stay refused.
func TestHTTPRemoteOptIn(t *testing.T) {
	withRoot(t)
	t.Setenv("SHMEM_ALLOW_HTTP_REMOTE", "1")
	if err := Add("lan", "http://10.0.0.5:8705/mcp", "tok"); err != nil {
		t.Errorf("http remote with SHMEM_ALLOW_HTTP_REMOTE=1: %v", err)
	}
	if err := Add("ftp", "ftp://shmem.example.com/mcp", "tok"); !errors.Is(err, ErrInvalidURL) {
		t.Errorf("ftp remote: got %v, want ErrInvalidURL", err)
	}
}

// Each sign-in records whether the server offers to answer then; the
// person's own choice of it outlives them, and doesn't follow to another
// server.
func TestAnswers(t *testing.T) {
	root := withRoot(t)
	const a, b = "https://a.example.com/mcp", "https://b.example.com/mcp"
	load := func() Remote {
		t.Helper()
		s, err := Load()
		if err != nil {
			t.Fatal(err)
		}
		r, _ := s.Get("origin")
		return r
	}
	signIn := func(url string, offers bool) bool {
		t.Helper()
		if _, _, err := Swap(Remote{Name: "origin", URL: url, Token: "tok", Answers: offers}); err != nil {
			t.Fatal(err)
		}
		return load().Answers
	}
	if signIn(a, false) {
		t.Fatal("a server answers without offering to")
	}
	if !signIn(a, true) {
		t.Error("the server's offer wasn't recorded")
	}
	if signIn(a, false) {
		t.Error("the server stopped offering, and still answers after a new sign-in")
	}
	if err := ChooseAnswers("origin"); err != nil {
		t.Fatal(err)
	}
	if !load().Answers || !signIn(a, true) || !signIn(a, false) {
		t.Error("the person's choice didn't outlive a new sign-in")
	}
	if signIn(b, false) {
		t.Error("the choice followed to another server")
	}
	if err := ChooseAnswers("nope"); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown remote: err = %v", err)
	}

	// A shmem from before the setting rewrites remotes.json with the
	// fields it knows, so none may be needed there.
	signIn(b, true)
	data, err := os.ReadFile(filepath.Join(root, "remotes.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "answers") {
		t.Errorf("remotes.json records who answers:\n%s", data)
	}
	if _, err := SetToken("origin", "renewed"); err != nil {
		t.Fatal(err)
	}
	if !load().Answers {
		t.Error("a renewed token dropped the server's offer")
	}
}
