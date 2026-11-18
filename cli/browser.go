package cli

import (
	"fmt"

	"github.com/second-moment-ai/shmem/internal/loginflow"
)

// openBrowser opens url with the OS URL handler (loginflow.OpenBrowser).
func openBrowser(url string) error { return loginflow.OpenBrowser(url) }

// reportBrowserOpen runs openBrowser and prints a copy/paste hint when
// the browser could not be opened. The serve loop continues either way.
func reportBrowserOpen(url string) {
	if err := openBrowser(url); err != nil {
		fmt.Printf("Could not open a browser (%v) — open %s manually.\n", err, url)
	}
}
