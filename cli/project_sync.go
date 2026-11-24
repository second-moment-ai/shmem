package cli

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/spf13/cobra"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/login"
	"github.com/second-moment-ai/shmem/internal/pending"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/remotes"
	shsync "github.com/second-moment-ai/shmem/internal/sync"
)

// The server's answers, as list_project_counts and unsync_project give
// them (mcpserver.ProjectCountsOutput, mcpserver.UnsyncProjectOutput).
type projectCounts struct {
	Counts map[string]int `json:"counts"`
}

type unsyncResult struct {
	Project    string   `json:"project"`
	DryRun     bool     `json:"dry_run"`
	Deleted    int      `json:"deleted"`
	Kept       int      `json:"kept"`
	SharedWith []string `json:"shared_with,omitempty"`
}

// localProjectCounts counts this machine's memories by project
// ("default" for facts in no project). Other accounts' spaces
// ("owner/name") are left out: they aren't this account's to sync.
func localProjectCounts() (map[string]int, error) {
	memDB, err := db.Open(projects.GetActiveDBPath(), llm.NewMockLLM(), nil)
	if err != nil {
		return nil, fmt.Errorf("open local db: %w", err)
	}
	defer memDB.Close()
	counts, err := memDB.Store.FactCountsByProject()
	if err != nil {
		return nil, fmt.Errorf("count facts by project: %w", err)
	}
	out := map[string]int{}
	for p, n := range counts {
		if strings.Contains(p, "/") || n <= 0 {
			continue
		}
		if p == "" {
			p = projects.DefaultProject
		}
		out[p] += n
	}
	return out, nil
}

// printSyncedProjects is `shmem admin project list` on a signed-in machine:
// each project's memories here and on the account, and which are this
// machine's only. ok false means the server can't count its projects
// (it predates list_project_counts), so the caller lists them its old
// way.
func printSyncedProjects(ctx context.Context, w io.Writer) (ok bool, err error) {
	var remote projectCounts
	_, ok, err = callRemoteToolStructured(ctx, "list_project_counts", nil, &remote)
	if err != nil && isUnknownToolErr(err) {
		return false, nil
	}
	if err != nil || !ok {
		return ok, err
	}
	local, err := localProjectCounts()
	if err != nil {
		return true, err
	}
	localOnly := projects.LoadLocalOnly()
	names := map[string]bool{}
	for p := range local {
		names[p] = true
	}
	for p := range remote.Counts {
		names[p] = true
	}
	for _, p := range projects.LocalOnlyProjects() {
		names[p] = true
	}
	if len(names) == 0 {
		fmt.Fprintln(w, "No projects yet: memory saved from now on shows up here.")
		return true, nil
	}
	sorted := make([]string, 0, len(names))
	for p := range names {
		sorted = append(sorted, p)
	}
	sort.Strings(sorted)

	width := len("Projects")
	for _, p := range sorted {
		width = max(width, len(p)+2)
	}
	count := func(n int) string {
		if n == 0 {
			return "—"
		}
		return shsync.FormatCount(n)
	}
	current := projects.GetCurrentProject()
	fmt.Fprintf(w, "%-*s %13s %13s\n", width, "Projects", "this machine", "account")
	for _, p := range sorted {
		here, there := local[p], remote.Counts[p]
		note := ""
		switch {
		case localOnly.Has(p) && there > 0:
			note = "local-only here; the account has memory other machines saved in it"
		case localOnly.Has(p):
			note = "local-only: stays on this machine"
		case there == 0 && here > 0:
			note = "this machine only: shmem push --all --project " + shellQuote(p)
		case here == 0 && there > 0:
			note = "on your other machines"
		}
		marker := " "
		if p == current {
			marker = "*"
		}
		line := fmt.Sprintf("%s %-*s %13s %13s", marker, width-2, p, count(here), count(there))
		if note != "" {
			line += "   " + note
		}
		fmt.Fprintln(w, line)
	}
	if current != "" && names[current] {
		fmt.Fprintln(w, "\n* = current project")
	}
	return true, nil
}

func newProjectUnsyncCmd() *cobra.Command {
	var yes bool
	cmd := &cobra.Command{
		Use:   "unsync <name>",
		Short: "Take a project off your account and keep it on this machine only",
		Long: `Makes a project's memory local to this machine again. On your account,
memories only in the project are deleted, and your other machines drop
their copies; memories also in other projects stay there and just leave
this one. This machine keeps all of it, marked local-only: it stays
searchable here, and new memory in the project doesn't sync.

A shared project is unshared first, after you confirm: its members lose
access. "default" names memory in no project.

To sync the project again: shmem admin project sync <name>`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runProjectUnsync(cmd.Context(), args[0], yes)
		},
	}
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "Skip the confirmation (scripts)")
	return cmd
}

// Prompt plumbing for project unsync; tests swap them.
var (
	unsyncIn          io.Reader = os.Stdin
	unsyncInteractive           = isInteractive
)

func runProjectUnsync(ctx context.Context, name string, yes bool) error {
	if name == "" {
		name = projects.DefaultProject
	}
	if name != projects.DefaultProject {
		if err := projects.ValidateProjectName(name); err != nil {
			return err
		}
	}
	s, err := remotes.Load()
	if err != nil {
		return err
	}
	r, ok := s.DefaultRemote()
	if !ok {
		return fmt.Errorf("this machine isn't signed in, so nothing syncs: %s is on this machine only already", name)
	}
	host := login.HostOf(r.URL)

	var plan unsyncResult
	_, ok, err = callRemoteToolStructured(ctx, "unsync_project", map[string]any{"name": name, "dry_run": true}, &plan)
	if err != nil && isUnknownToolErr(err) {
		return fmt.Errorf("%s can't unsync projects yet; it needs a newer shmem server", host)
	}
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%s gave no answer to unsync_project", host)
	}
	local, err := localProjectCounts()
	if err != nil {
		return err
	}

	fmt.Printf("Unsync project %q from your account on %s?\n", name, host)
	fmt.Printf("  %s on this machine stay here, local-only: they stop syncing.\n", countMemories(local[name]))
	if plan.Deleted > 0 {
		fmt.Printf("  %s on your account are deleted there and from your other machines.\n", countMemories(plan.Deleted))
	}
	if plan.Kept > 0 {
		fmt.Printf("  %s stay on your account in other projects; they leave %q there.\n", countMemories(plan.Kept), name)
	}
	if plan.Deleted == 0 && plan.Kept == 0 {
		fmt.Printf("  Your account holds nothing in %q.\n", name)
	}
	if len(plan.SharedWith) > 0 {
		fmt.Printf("  %q is shared with %s. Unsyncing unshares it first: they lose access to it.\n", name, strings.Join(plan.SharedWith, ", "))
	}
	if !yes {
		if !unsyncInteractive() {
			return fmt.Errorf("not unsynced: there's no terminal to confirm on. Re-run with --yes to unsync %q", name)
		}
		fmt.Print("\nType the project name to confirm: ")
		line, _ := bufio.NewReader(unsyncIn).ReadString('\n')
		if strings.TrimSpace(line) != name {
			fmt.Println("Cancelled. Nothing changed.")
			return nil
		}
	}

	if len(plan.SharedWith) > 0 {
		if _, err := callRemoteTool(ctx, "unshare_project", map[string]any{"project": name}); err != nil {
			return fmt.Errorf("unsharing %q failed, so nothing was unsynced: %w", name, err)
		}
		projects.RemoveGrantMirror(name, "")
		fmt.Printf("Unshared %q.\n", name)
	}

	// Local-only first: from here no write in the project queues, and
	// the delete and unsync events the server is about to write leave
	// this machine's copies alone. Then what is already queued is
	// withdrawn, so no drain sends it after the project is gone.
	if err := projects.SetLocalOnly(name, true); err != nil {
		return fmt.Errorf("marking %q local-only: %w", name, err)
	}
	if err := withdrawQueued(name); err != nil {
		return fmt.Errorf("%q is local-only here, but withdrawing its queued uploads failed: %w\nRun shmem admin project unsync %s again to finish", name, err, name)
	}

	var res unsyncResult
	if _, _, err := callRemoteToolStructured(ctx, "unsync_project", map[string]any{"name": name}, &res); err != nil {
		return fmt.Errorf("%q is local-only here, but taking it off your account didn't finish: %w\nRun shmem admin project unsync %s again to finish", name, err, name)
	}
	fmt.Printf("Unsynced %q: %s deleted from your account", name, countMemories(res.Deleted))
	if res.Kept > 0 {
		fmt.Printf(", %s still there in other projects", countMemories(res.Kept))
	}
	fmt.Println(".")
	fmt.Printf("It's local-only on this machine now: its memory stays here, and new memory in it doesn't sync.\nTo sync it again: shmem admin project sync %s\n", shellQuote(name))
	return nil
}

// withdrawQueued takes project's writes out of the push queue.
func withdrawQueued(project string) error {
	dir := filepath.Join(projects.GetShmemRoot(), "pending")
	if _, err := os.Stat(dir); err != nil {
		return nil
	}
	q, err := pending.Open(dir)
	if err != nil {
		return err
	}
	defer q.Close()
	_, err = q.RemoveProject(project)
	return err
}

func newProjectSyncCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "sync <name>",
		Short: "Sync a local-only project again, uploading its memory to your account",
		Long: `Undoes shmem admin project unsync: the project stops being local-only on this
machine, its memory here uploads to your account, and new memory in it
syncs again.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runProjectSync(args[0])
		},
	}
}

func runProjectSync(name string) error {
	if name == "" {
		name = projects.DefaultProject
	}
	if !hostedEnabled() {
		return fmt.Errorf("this machine isn't signed in, so nothing syncs. To sign in: shmem login")
	}
	if !projects.IsLocalOnly(name) {
		fmt.Printf("%q isn't local-only: it already syncs. To upload what's here anyway: shmem push --all --project %s\n", name, shellQuote(name))
		return nil
	}
	if err := projects.SetLocalOnly(name, false); err != nil {
		return err
	}
	fmt.Printf("%q syncs again. Uploading its memory from this machine:\n\n", name)
	if err := runPushAll("", 100, 4, []string{name}); err != nil {
		return fmt.Errorf("%w\nRe-run shmem push --all --project %s to finish the upload", err, shellQuote(name))
	}
	return nil
}

func countMemories(n int) string {
	if n == 1 {
		return "1 memory"
	}
	return shsync.FormatCount(n) + " memories"
}
