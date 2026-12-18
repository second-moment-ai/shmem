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
	"github.com/second-moment-ai/shmem/internal/scope"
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
	Others     int      `json:"others,omitempty"`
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
	out := projects.FoldCounts(counts)
	for p := range out {
		if projects.IsSharedSpace(p) {
			delete(out, p)
		}
	}
	return out, nil
}

// printSyncedProjects is `shmem admin project list` on a signed-in machine:
// each project's memories here and on the account, and which are this
// machine's only. ok false means the server can't count its projects
// (it predates list_project_counts), so the caller lists them its old
// way. So does any failure to count: a server that predates the tool,
// or one that doesn't authenticate accounts.
func printSyncedProjects(ctx context.Context, w io.Writer) (ok bool, err error) {
	var remote projectCounts
	if _, ok, err = callRemoteToolStructured(ctx, "list_project_counts", nil, &remote); err != nil || !ok {
		return false, nil
	}
	local, err := localProjectCounts()
	if err != nil {
		return true, err
	}
	localOnly := projects.LoadLocalOnly()
	stays := scope.LoadLocal()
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
		case stays.Unlisted(p) && here == 0:
			note = "on your account, not on this machine: run shmem init in its folder to add it"
		case stays.Unlisted(p):
			note = "not added on this machine (scoped mode): stays here, doesn't sync"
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
	name = projects.DisplayName(name)
	if err := projects.ValidTag(name); err != nil {
		return err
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
	_, ok, err = callRemoteToolStructured(ctx, "unsync_project", unsyncArgs(name, true), &plan)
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
	if plan.Others > 0 {
		fmt.Printf("  %s other people wrote into %q stay on your account; they're theirs, not this machine's to keep.\n", countMemories(plan.Others), name)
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
	if _, _, err := callRemoteToolStructured(ctx, "unsync_project", unsyncArgs(name, false), &res); err != nil {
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

// unsyncArgs are unsync_project's arguments: the project, and this
// machine's author stamp, which its older memories may carry as their
// owner instead of the account.
func unsyncArgs(name string, dryRun bool) map[string]any {
	args := map[string]any{"name": name}
	if dryRun {
		args["dry_run"] = true
	}
	if stamp := os.Getenv("SHMEM_CALLER_USER"); stamp != "" {
		args["also_mine"] = []string{stamp}
	}
	return args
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
			return runProjectSync(cmd.Context(), args[0])
		},
	}
}

func runProjectSync(ctx context.Context, name string) error {
	name = projects.DisplayName(name)
	s, err := remotes.Load()
	if err != nil {
		return err
	}
	r, ok := s.DefaultRemote()
	if !ok {
		return fmt.Errorf("this machine isn't signed in, so nothing syncs. To sign in: shmem login")
	}
	if scope.LoadLocal().Unlisted(name) {
		return fmt.Errorf("%q isn't one of the projects this machine captures (scoped mode), so it doesn't sync. To add it: run shmem init in its folder", name)
	}
	if !projects.IsLocalOnly(name) {
		fmt.Printf("%q isn't local-only: it already syncs. To upload what's here anyway: shmem push --all --project %s\n", name, shellQuote(name))
		return nil
	}
	// Catch up first, while the project is still local-only: the delete
	// and unsync events its unsync wrote must be read as this machine's
	// own, which they are only while the mark stands. Read after the
	// mark is gone, they would delete the copies about to upload.
	if _, err := pullSinceCursor(r.Name, loginPullTimeout, false, nil); err != nil {
		return fmt.Errorf("catching up from your account first failed, so %q stays local-only: %w\nRun shmem admin project sync %s again", name, err, shellQuote(name))
	}
	if err := projects.SetLocalOnly(name, false); err != nil {
		return err
	}
	fmt.Printf("%q syncs again. Uploading its memory from this machine:\n\n", name)
	if err := runPushAll(r.Name, 100, 4, []string{name}); err != nil {
		return fmt.Errorf("%w\nRe-run shmem push --all --project %s to finish the upload", err, shellQuote(name))
	}
	// A full upload sends each fact under its primary project only, and
	// a fact the account still holds (unsync kept it in another project)
	// is folded there without a new membership. Put those back in the
	// project on the account.
	if n, failed := replaceMemberships(ctx, name); n > 0 || failed > 0 {
		fmt.Printf("Put %s that are also in other projects back in %q on your account.\n", countMemories(n), name)
		if failed > 0 {
			fmt.Fprintf(os.Stderr, "warning: %s couldn't be put back; run shmem admin project sync %s again later\n", countMemories(failed), shellQuote(name))
		}
	}
	return nil
}

// replaceMemberships places this machine's own memories that are in
// project and in other projects in project on the account, returning
// how many were placed and how many failed. One already placed counts
// as placed.
func replaceMemberships(ctx context.Context, project string) (placed, failed int) {
	memDB, err := db.Open(projects.GetActiveDBPath(), llm.NewMockLLM(), nil)
	if err != nil {
		return 0, 0
	}
	in, err := memDB.Store.FactIDsInProjects([]string{project})
	var ids []string
	if err == nil {
		account, stamp := shsync.CachedAccount(""), os.Getenv("SHMEM_CALLER_USER")
		for id := range in {
			f, gerr := memDB.Store.Get(id)
			ms, merr := memDB.Store.MembershipsOf(id)
			if gerr != nil || merr != nil || f == nil || len(ms) < 2 || !shsync.FullUploadFact(*f, account, stamp) {
				continue
			}
			ids = append(ids, string(id))
		}
	}
	memDB.Close()
	sort.Strings(ids)
	for _, id := range ids {
		_, err := callRemoteTool(ctx, "add_membership", map[string]any{"fact_id": id, "project": project})
		switch {
		case err == nil, err != nil && strings.Contains(err.Error(), "is already in project"):
			placed++
		default:
			failed++
		}
	}
	return placed, failed
}

func countMemories(n int) string {
	if n == 1 {
		return "1 memory"
	}
	return shsync.FormatCount(n) + " memories"
}
