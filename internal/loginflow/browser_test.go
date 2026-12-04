package loginflow

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// The sign-in URL carries state and a PKCE challenge; the opener's
// arguments are visible to every local user, so they must hold only the
// path of a private page that redirects there.
func TestOpenBrowserPage_URLStaysOutOfArgv(t *testing.T) {
	var opened string
	orig := runOpener
	runOpener = func(target string) error { opened = target; return nil }
	t.Cleanup(func() { runOpener = orig })

	url := "https://auth.example.com/authorize?client_id=c&state=s3cr3tState&code_challenge=ch4llenge&redirect_uri=http%3A%2F%2F127.0.0.1%3A5000%2Fcallback"
	remove, err := OpenBrowserPage(url)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(opened, "s3cr3tState") || strings.Contains(opened, "ch4llenge") || strings.Contains(opened, "://") {
		t.Fatalf("opener was given the URL: %q", opened)
	}
	page, err := os.ReadFile(opened)
	if err != nil {
		t.Fatalf("opened target isn't a readable file: %v", err)
	}
	escaped := strings.ReplaceAll(url, "&", "&amp;")
	if !strings.Contains(string(page), `http-equiv="refresh" content="0;url=`+escaped+`"`) || !strings.Contains(string(page), `href="`+escaped+`"`) {
		t.Errorf("page doesn't redirect to the URL:\n%s", page)
	}
	if runtime.GOOS != "windows" {
		for p, want := range map[string]os.FileMode{opened: 0o600, filepath.Dir(opened): 0o700} {
			fi, err := os.Stat(p)
			if err != nil {
				t.Fatal(err)
			}
			if fi.Mode().Perm() != want {
				t.Errorf("%s: mode %v, want %v", p, fi.Mode().Perm(), want)
			}
		}
	}
	remove()
	if _, err := os.Stat(filepath.Dir(opened)); !os.IsNotExist(err) {
		t.Errorf("page directory left behind: %v", err)
	}
}

// A failed opener leaves nothing behind.
func TestOpenBrowserPage_RemovesPageOnOpenerFailure(t *testing.T) {
	var opened string
	orig := runOpener
	runOpener = func(target string) error { opened = target; return os.ErrPermission }
	t.Cleanup(func() { runOpener = orig })
	if _, err := OpenBrowserPage("https://example.com/"); err == nil {
		t.Fatal("want the opener's error")
	}
	if _, err := os.Stat(filepath.Dir(opened)); !os.IsNotExist(err) {
		t.Errorf("page directory left behind: %v", err)
	}
}
