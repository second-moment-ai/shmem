package cli

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/second-moment-ai/shmem/internal/loginflow"
	"github.com/second-moment-ai/shmem/internal/scope"
)

// login's --sync values.
const (
	syncAsk  = "ask"
	syncAll  = "all"
	syncNone = "none"
)

// checkSyncFlags rejects --sync values login doesn't know, and
// --sync-project alongside a --sync answer it contradicts.
func checkSyncFlags(o loginOptions) error {
	switch o.Sync {
	case "", syncAsk, syncAll, syncNone:
	default:
		return fmt.Errorf("--sync takes ask, all or none, not %q", o.Sync)
	}
	if len(o.SyncProjects) > 0 && (o.Sync == syncAll || o.Sync == syncNone) {
		return fmt.Errorf("--sync-project picks the projects that sync, so it can't go with --sync %s", o.Sync)
	}
	return nil
}

// loginSyncInteractive reports whether login can ask which projects
// sync; a var so tests choose.
var loginSyncInteractive = isInteractive

// chooseSync decides, at a first sync, which of this machine's projects
// sync with the account (loginflow.SyncChoice): what the flags say,
// else what the person answers. answered is false when nobody could be
// asked (no terminal) or they stopped (Ctrl-C): the projects stay held
// and the choice pending (loginflow.PendingChoice), to be made later.
func chooseSync(ctx context.Context, res *loginflow.Result, o loginOptions) (choice loginflow.SyncChoice, answered bool) {
	switch o.Sync {
	case syncAll:
		return loginflow.SyncChoice{All: true}, true
	case syncNone:
		return loginflow.SyncChoice{}, true
	}
	local, total, err := loginflow.LocalProjects(res.Account)
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: couldn't list this machine's projects: %v\n", err)
	}
	if len(o.SyncProjects) > 0 {
		var known []string
		for _, p := range o.SyncProjects {
			if err == nil && !hasProject(local, p) {
				fmt.Fprintf(os.Stderr, "warning: this machine has no memory in project %q; skipping it\n", p)
			} else if !containsString(known, p) {
				known = append(known, p)
			}
		}
		return loginflow.SyncChoice{Projects: known}, true
	}
	if err == nil && total == 0 {
		return loginflow.SyncChoice{}, true
	}
	// On a scoped machine the projects were each added by hand (shmem
	// init), which is the choice: they sync unless the person says
	// otherwise, and with no terminal there is nothing left to ask.
	scoped := scope.Load().Scoped
	if scoped && !loginSyncInteractive() {
		return loginflow.SyncChoice{All: true}, true
	}
	if !loginSyncInteractive() {
		if err == nil {
			fmt.Println()
			fmt.Println(loginflow.SyncQuestionText(local, total, res.Host, false))
		}
		fmt.Println("None of them sync for now: there's no terminal to ask on. To choose later: shmem login")
		fmt.Println()
		return loginflow.SyncChoice{}, false
	}

	defer fmt.Println()
	fmt.Println()
	if err == nil {
		fmt.Println(loginflow.SyncQuestionText(local, total, res.Host, true))
	}
	fmt.Println()
	fmt.Println("  a  all of them sync")
	fmt.Println("  n  none sync; keep them all on this machine")
	switch {
	case scoped && len(local) > 0:
		fmt.Println("  p  pick the projects that sync")
		fmt.Print("Sync? [A/n/p]: ")
	case scoped:
		fmt.Print("Sync? [A/n]: ")
	case len(local) > 0:
		fmt.Println("  p  pick the projects that sync")
		fmt.Print("Sync? [a/N/p]: ")
	default:
		fmt.Print("Sync? [a/N]: ")
	}
	line, ok := readAnswer(ctx)
	if !ok {
		return loginflow.SyncChoice{}, false
	}
	answer := strings.ToLower(strings.TrimSpace(line))
	if scoped && answer == "" {
		answer = "a"
	}
	switch answer {
	case "a", "all":
		return loginflow.SyncChoice{All: true}, true
	case "p", "pick":
		if len(local) > 0 {
			break
		}
		fallthrough
	default:
		return loginflow.SyncChoice{}, true
	}
	fmt.Print("Projects that sync (numbers or names, separated by commas): ")
	line, ok = readAnswer(ctx)
	if !ok {
		return loginflow.SyncChoice{}, false
	}
	return loginflow.SyncChoice{Projects: pickProjects(line, local)}, true
}

// applyChoice makes the person's choice of projects at a first sync, or,
// with no answer, leaves every project held and the choice pending. It
// returns whether anything is to upload, and the projects kept here.
func applyChoice(ctx context.Context, res *loginflow.Result, o loginOptions) (upload bool, kept []loginflow.ProjectCount) {
	choice, answered := chooseSync(ctx, res, o)
	if !answered {
		held, _, _ := loginflow.LocalProjects(res.Account)
		return false, held
	}
	synced, kept, err := loginflow.ApplySyncChoice(res.Account, choice)
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: applying your choice of projects: %v\nThis machine's projects stay on it for now. To choose again: shmem login\n", err)
	}
	return len(synced) > 0, kept
}

// readAnswer reads one line typed at a question; false on Ctrl-C or
// the end of input.
func readAnswer(ctx context.Context) (string, bool) {
	select {
	case <-ctx.Done():
		fmt.Println()
		return "", false
	case line, ok := <-inputLines():
		return line, ok
	}
}

// pickProjects resolves an answer of list numbers or project names
// against local, in the order given and without repeats. What it can't
// resolve is said and skipped.
func pickProjects(answer string, local []loginflow.ProjectCount) []string {
	var out []string
	for _, tok := range strings.FieldsFunc(answer, func(r rune) bool { return r == ',' || r == ' ' || r == '\t' }) {
		name := ""
		if n, err := strconv.Atoi(tok); err == nil && n >= 1 && n <= min(len(local), loginflow.MaxListed) {
			name = local[n-1].Name
		} else if hasProject(local, tok) {
			name = tok
		}
		if name == "" {
			fmt.Printf("  no project %q here; skipping it\n", tok)
			continue
		}
		if !containsString(out, name) {
			out = append(out, name)
		}
	}
	return out
}

func hasProject(local []loginflow.ProjectCount, name string) bool {
	for _, p := range local {
		if p.Name == name {
			return true
		}
	}
	return false
}

func containsString(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}
