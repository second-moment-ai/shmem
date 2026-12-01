package cli

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"

	"github.com/second-moment-ai/shmem/internal/account"
	"github.com/second-moment-ai/shmem/internal/loginflow"
)

// installConfirmAllow asks whether Claude Code may run shmem's memory
// tools without review; a var so tests can answer.
var installConfirmAllow = func(ctx context.Context) bool {
	return confirmOnTerminal(ctx, &loginflow.Question{
		Text:   "Claude Code's auto mode reviews each tool call, and can refuse a memory call.",
		Prompt: "Let it run shmem's memory tools (read and add memory, not delete or share) without review?",
	})
}

// installCanAsk reports whether install can ask on a terminal; a var so
// tests can ask.
var installCanAsk = isInteractive

// installMemoryToolsAllow handles Claude Code's allow rules for the
// memory tools: --allow-memory-tools answers for the user; otherwise an
// earlier yes is kept current, an earlier no is kept, and with no answer
// yet install asks on a terminal or says how.
func installMemoryToolsAllow(opts installOpts) {
	switch opts.allowMemory {
	case "yes":
		allowMemoryTools()
		return
	case "no":
		removed, err := account.DeclineMemoryTools()
		if err != nil {
			fmt.Printf("  %s %s: %v\n", markFail(), bold("Claude Code"), err)
			return
		}
		if len(removed) > 0 {
			fmt.Printf("  %s %s: removed the %d allow rules shmem wrote for its memory tools\n", markOK(), bold("Claude Code"), len(removed))
		}
		return
	}
	switch account.MemoryToolsStatus() {
	case account.MemoryToolsAllowed:
		_, _ = account.SyncMemoryTools()
		return
	case account.MemoryToolsDeclined:
		return
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if opts.noPrompt || !installCanAsk() {
		fmt.Printf("  %s Claude Code's auto mode may refuse some memory calls. To allow the memory tools: %s\n",
			markNote(), cyan("shmem install --allow-memory-tools"))
		return
	}
	if installConfirmAllow(ctx) {
		allowMemoryTools()
		return
	}
	if ctx.Err() != nil {
		return // Ctrl-C is no answer; ask again next time
	}
	if _, err := account.DeclineMemoryTools(); err == nil {
		fmt.Println(dim("    Not allowed. To allow them later: shmem install --allow-memory-tools"))
	}
}

func allowMemoryTools() {
	added, err := account.AllowMemoryTools()
	if err != nil {
		fmt.Printf("  %s %s: allow memory tools: %v\n", markFail(), bold("Claude Code"), err)
		return
	}
	if len(added) > 0 {
		fmt.Printf("  %s %s: memory tools allowed in %s (permissions.allow)\n", markOK(), bold("Claude Code"), tildePath(filepath.Join(claudeConfigDir(), "settings.json")))
	} else {
		fmt.Printf("  %s %s: memory tools already allowed\n", markOK(), bold("Claude Code"))
	}
}
