package cli

import (
	"fmt"

	"github.com/second-moment-ai/shmem/internal/loginflow"
)

// reportBrowserOpen runs loginflow.OpenBrowser and prints a copy/paste hint when
// the browser could not be opened. The serve loop continues either way.
func reportBrowserOpen(url string) {
	if err := loginflow.OpenBrowser(url); err != nil {
		fmt.Printf("Could not open a browser (%v) — open %s manually.\n", err, url)
	}
}
