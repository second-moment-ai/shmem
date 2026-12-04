package loginflow

import (
	"fmt"
	"html"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// pageTTL is how long OpenBrowser keeps its redirect page: long enough
// for the browser to load it after the opener hands off.
const pageTTL = time.Minute

// OpenBrowser opens url with the OS URL handler and reports failure so
// callers can tell the user to open the URL themselves. Failure is a real
// case, not a corner: sandboxes that block app launches (e.g. Claude
// Code's Bash sandbox on macOS blocks the Apple Events `open` needs)
// make the opener exit non-zero while the served URL still works.
//
// The URL goes through a redirect page (see OpenBrowserPage), removed
// after a minute.
func OpenBrowser(url string) error {
	remove, err := OpenBrowserPage(url)
	time.AfterFunc(pageTTL, remove)
	return err
}

// OpenBrowserPage opens url by way of a private local page that
// redirects to it, so the URL never appears in the opener's arguments:
// any local user can read those from the process list, and a sign-in
// URL's state and PKCE challenge or a dashboard token must not leak
// there. Call remove once the browser has had time to load the page;
// it is safe to call more than once, and is a no-op after an error.
func OpenBrowserPage(url string) (remove func(), err error) {
	path, remove, err := writeRedirectPage(url)
	if err != nil {
		return func() {}, err
	}
	if err := runOpener(path); err != nil {
		remove()
		return func() {}, err
	}
	return remove, nil
}

// writeRedirectPage writes a page that redirects to url into a fresh
// directory only this user can read (MkdirTemp creates it 0700).
func writeRedirectPage(url string) (path string, remove func(), err error) {
	dir, err := os.MkdirTemp("", "shmem-open-")
	if err != nil {
		return "", nil, fmt.Errorf("writing the page to open: %w", err)
	}
	remove = func() { os.RemoveAll(dir) }
	u := html.EscapeString(url)
	page := `<!doctype html><html><head><meta charset="utf-8">` +
		`<meta name="referrer" content="no-referrer">` +
		`<meta http-equiv="refresh" content="0;url=` + u + `">` +
		`<title>shmem</title></head><body><p><a href="` + u + `">Continue to shmem</a></p></body></html>`
	path = filepath.Join(dir, "open.html")
	if err := os.WriteFile(path, []byte(page), 0o600); err != nil {
		remove()
		return "", nil, fmt.Errorf("writing the page to open: %w", err)
	}
	return path, remove, nil
}

// runOpener hands target (a URL or a local file) to the OS handler; a
// var so tests can see what would be opened.
var runOpener = func(target string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", target)
	case "linux":
		cmd = exec.Command("xdg-open", target)
	case "windows":
		// FileProtocolHandler opens a local .html file with the
		// default browser, as it does a URL.
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", target)
	default:
		return fmt.Errorf("no URL opener known for %s", runtime.GOOS)
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		if msg := strings.TrimSpace(string(out)); msg != "" {
			return fmt.Errorf("%s: %s", cmd.Path, msg)
		}
		return fmt.Errorf("%s: %w", cmd.Path, err)
	}
	return nil
}
