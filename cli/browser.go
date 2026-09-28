package cli

import (
	"fmt"
	"os/exec"
	"runtime"
	"strings"
)

// openBrowser opens url with the OS URL handler and reports failure so
// callers can tell the user to open the URL themselves. Failure is a real
// case, not a corner: sandboxes that block app launches (e.g. Claude
// Code's Bash sandbox on macOS blocks the Apple Events `open` needs)
// make the opener exit non-zero while the served URL still works.
func openBrowser(url string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", url)
	case "linux":
		cmd = exec.Command("xdg-open", url)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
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

// reportBrowserOpen runs openBrowser and prints a copy/paste hint when
// the browser could not be opened. The serve loop continues either way.
func reportBrowserOpen(url string) {
	if err := openBrowser(url); err != nil {
		fmt.Printf("Could not open a browser (%v) — open %s manually.\n", err, url)
	}
}
