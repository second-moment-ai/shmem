package cli

import (
	"fmt"
	"os"
	"os/exec"
	"strings"

	"github.com/mattn/go-isatty"
)

// pageOrPrint writes s through a pager when stdout is an interactive
// terminal, and prints it directly otherwise — the git-style default, so
// a long fact or nomination body is scrollable at a TTY but stays plain
// in pipes, scripts, and non-interactive runs.
//
// The pager is $SHMEM_PAGER, then $PAGER, then `less -FRX` (-F: skip the
// pager when the output fits one screen, so short facts still print
// inline; -R: keep color; -X: leave the scrollback intact on quit).
// Paging is skipped when noPager is set, when stdout is not a TTY, or
// when the pager resolves to "cat"/"off".
func pageOrPrint(s string, noPager bool) {
	if noPager || !isatty.IsTerminal(os.Stdout.Fd()) {
		fmt.Print(s)
		return
	}
	pager := os.Getenv("SHMEM_PAGER")
	if pager == "" {
		pager = os.Getenv("PAGER")
	}
	if pager == "" {
		pager = "less -FRX"
	}
	if pager == "cat" || pager == "off" {
		fmt.Print(s)
		return
	}
	parts := strings.Fields(pager)
	if len(parts) == 0 {
		// A whitespace-only pager value is no pager.
		fmt.Print(s)
		return
	}
	cmd := exec.Command(parts[0], parts[1:]...)
	cmd.Stdin = strings.NewReader(s)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil && cmd.Process == nil {
		// The pager never STARTED (missing binary, bad path, not
		// executable — reported as *exec.Error OR *fs.PathError depending
		// on the form). Don't drop the content the user asked to see. If
		// it did start and exited non-zero — e.g. the user quit `less`
		// early — cmd.Process is set and the content was already shown, so
		// re-printing would double the output.
		fmt.Print(s)
	}
}
