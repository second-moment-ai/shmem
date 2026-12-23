package cli

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/second-moment-ai/shmem/internal/collab"
	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/push"
	"github.com/second-moment-ai/shmem/internal/sync"
	"github.com/second-moment-ai/shmem/internal/types"
)

// PROTOTYPE: `shmem nudge` and the collab sweep. See internal/collab for
// the design. Everything here rides on shared projects: a nudge is a
// fact in one, so it reaches whoever can read that project.

func newNudgeCmd() *cobra.Command {
	var re, project string
	cmd := &cobra.Command{
		Use:   "nudge TO MESSAGE...",
		Short: "Send a teammate's agent a nudge through a shared project (prototype)",
		Long: `PROTOTYPE. Leave a note for a teammate's agent. The nudge is an
ordinary fact in a shared project (the current directory's, or
--project), tagged so the teammate's next prompt carries it to their
agent. TO is one account name, or several separated by commas.

  shmem nudge bob "Can you review the config migration before Friday?"
  shmem nudge bob "This changes what you wrote here" --re <fact-id>
  shmem nudge reply <id> "Done, merged it"            # a follow-up
  shmem nudge reply <id> "Settled: keep v1 until March" --resolve
  shmem nudge list                                    # open threads
  shmem nudge show <id>                               # one thread, with what it is about

Conflicts are found for you: after each pull, teammates' new facts are
checked against your own shared facts, and a contradiction becomes a
conflict thread addressed to both of you. SHMEM_COLLAB=off turns the
check and the delivery off. Delivery rides on push (SHMEM_PUSH=on):
what arrives is handed to your agent with your next prompt, or between
its tool calls.`,
		Args: cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			return withCollab(func(c *collabCtx) error {
				proj, err := c.ownProject(project)
				if err != nil {
					return err
				}
				meta := map[string]string{collab.MetaKind: collab.KindNudge, collab.MetaTo: args[0]}
				if re != "" {
					meta[collab.MetaRe] = re
				}
				id, err := c.write(strings.Join(args[1:], " "), proj, meta)
				if err != nil {
					return err
				}
				fmt.Printf("Nudged %s (%s) via project %s.\n", args[0], id, proj)
				return nil
			})
		},
	}
	cmd.Flags().StringVar(&re, "re", "", "Fact id(s) the nudge is about, comma-separated")
	cmd.Flags().StringVar(&project, "project", "", "Your shared project to send through (default: this directory's)")
	cmd.AddCommand(newNudgeReplyCmd(), newNudgeListCmd(), newNudgeShowCmd(), newNudgeSweepCmd())
	return cmd
}

func newNudgeReplyCmd() *cobra.Command {
	var resolve bool
	var project string
	cmd := &cobra.Command{
		Use:   "reply ID MESSAGE...",
		Short: "Follow up on a nudge or conflict (prototype)",
		Args:  cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			return withCollab(func(c *collabCtx) error {
				threads, err := collab.Threads(c.db)
				if err != nil {
					return err
				}
				parent, t, err := findCollab(threads, args[0])
				if err != nil {
					return err
				}
				// Address the reply to everyone in the thread but me.
				var to []string
				for p := range t.Participants() {
					if p != "" && !c.isMe(p) {
						to = append(to, p)
					}
				}
				if len(to) == 0 {
					return fmt.Errorf("nobody else is in thread %s", short(parent.ID))
				}
				proj, err := c.ownProject(project)
				if err != nil {
					proj, err = c.threadProject(t)
					if err != nil {
						return err
					}
				}
				meta := map[string]string{
					collab.MetaKind: collab.KindNudge,
					collab.MetaTo:   strings.Join(to, ","),
					collab.MetaRe:   string(parent.ID),
				}
				if resolve {
					meta[collab.MetaStatus] = collab.StatusResolved
				}
				id, err := c.write(strings.Join(args[1:], " "), proj, meta)
				if err != nil {
					return err
				}
				collab.Seen(t.IDs()) // answered: no need to announce it again
				verb := "Replied"
				if resolve {
					verb = "Resolved"
				}
				fmt.Printf("%s to %s (%s) in thread %s.\n", verb, strings.Join(to, ", "), id, short(t.Root.ID))
				return nil
			})
		},
	}
	cmd.Flags().BoolVar(&resolve, "resolve", false, "Mark the thread resolved")
	cmd.Flags().StringVar(&project, "project", "", "Your shared project to send through (default: this directory's, else the thread's)")
	return cmd
}

func newNudgeListCmd() *cobra.Command {
	var all bool
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List nudge and conflict threads you are in (prototype)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return withCollab(func(c *collabCtx) error {
				threads, err := collab.Threads(c.db)
				if err != nil {
					return err
				}
				n := 0
				for _, t := range threads {
					in := false
					for p := range t.Participants() {
						in = in || c.isMe(p)
					}
					if !in || (!all && t.Resolved()) {
						continue
					}
					n++
					fmt.Println(c.threadLine(t))
				}
				if n == 0 {
					fmt.Println("No open nudges or conflicts.")
				}
				return nil
			})
		},
	}
	cmd.Flags().BoolVar(&all, "all", false, "Include resolved threads")
	return cmd
}

func newNudgeShowCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "show ID",
		Short: "Show a nudge or conflict thread and the facts it is about (prototype)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return withCollab(func(c *collabCtx) error {
				threads, err := collab.Threads(c.db)
				if err != nil {
					return err
				}
				_, t, err := findCollab(threads, args[0])
				if err != nil {
					return err
				}
				collab.Seen(t.IDs()) // seen
				fmt.Println(c.threadLine(t))
				fmt.Println()
				for _, f := range append([]types.Fact{t.Root}, t.Replies...) {
					fmt.Printf("  %s  %s → %s  [%s]\n", f.Timestamp.Local().Format("Jan 2 15:04"),
						collab.Author(f), f.Metadata[collab.MetaTo], short(f.ID))
					fmt.Printf("    %s\n", f.Content)
					if f.Metadata[collab.MetaStatus] == collab.StatusResolved {
						fmt.Println("    (resolved the thread)")
					}
				}
				refs := collab.List(t.Root.Metadata[collab.MetaRe])
				if len(refs) > 0 {
					fmt.Println("\n  About:")
				}
				for _, id := range refs {
					f, err := c.db.Get(types.FactID(id))
					if err != nil || f == nil {
						fmt.Printf("    [%s] (not on this machine)\n", short(types.FactID(id)))
						continue
					}
					fmt.Printf("    [%s] %s, %s, in %s:\n      %s\n", short(f.ID), collab.Author(*f),
						f.Timestamp.Local().Format("Jan 2 15:04"), f.Project, collab.Snippet(f.Content, 700))
				}
				return nil
			})
		},
	}
}

// newNudgeSweepCmd is the detached pull-and-sweep the hooks start.
func newNudgeSweepCmd() *cobra.Command {
	return &cobra.Command{
		Use:    "sweep",
		Short:  "Pull and run the collab sweep (used by hooks)",
		Hidden: true,
		Args:   cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			memDB, err := db.Open(projects.GetActiveDBPath(), llm.NewMockLLM(), nil)
			if err != nil {
				return nil
			}
			defer memDB.Close()
			synced, closer := openHostedSync(memDB)
			if synced == nil {
				return nil
			}
			defer closer()
			ctx, cancel := context.WithTimeout(context.Background(), backgroundPullTimeout)
			defer cancel()
			_, _ = synced.RefreshAccount(ctx)
			// The pull sweeps shared projects too (debounced by
			// SHMEM_SWEEP_INTERVAL); the collab sweep reads what arrived.
			_ = synced.PullThenRead(ctx)
			runCollabSweep(memDB, synced)
			return nil
		},
	}
}

// maybeSpawnCollabSweep starts `shmem nudge sweep` detached when one is
// due. The hooks call it (prompt, tool use, Stop); what it finds goes to
// push's user queue, which the next prompt or tool-use hook delivers.
// It rides on push, so it is off unless SHMEM_PUSH=on. Local file reads
// only; the work runs outside the hook.
func maybeSpawnCollabSweep() {
	if !push.Enabled() || os.Getenv("SHMEM_COLLAB") == "off" || !hostedEnabled() || !collab.SweepDue(sync.SweepInterval()) {
		return
	}
	collab.MarkSweepStarted()
	exe, err := os.Executable()
	if err != nil {
		return
	}
	c := exec.Command(exe, "nudge", "sweep")
	c.Stdout, c.Stderr, c.Stdin = nil, nil, nil
	if err := c.Start(); err == nil {
		_ = c.Process.Release()
	}
}

// collabCtx is an open store, its sync, and who I am.
type collabCtx struct {
	db     *db.MemoryDB
	synced *sync.SyncedMemoryDB
	me     []string
}

// withCollab opens the store, pulls (which also runs the collab sweep),
// and runs fn.
func withCollab(fn func(*collabCtx) error) error {
	memDB, err := db.Open(projects.GetActiveDBPath(), llm.NewMockLLM(), nil)
	if err != nil {
		return fmt.Errorf("open local DB: %w", err)
	}
	defer memDB.Close()
	synced, closer := openHostedSync(memDB)
	if synced == nil {
		return fmt.Errorf("nudges travel through a shared project, which needs a remote: run `shmem login` first")
	}
	defer closer()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_, _ = synced.RefreshAccount(ctx)
	_ = synced.PullThenRead(ctx, sync.PullOptions{Wait: true})
	c := &collabCtx{db: memDB, synced: synced, me: collabNames(synced)}
	runCollabSweep(memDB, synced)
	return fn(c)
}

// collabNames are this user's names: the account and the author stamp.
func collabNames(synced *sync.SyncedMemoryDB) []string {
	names := []string{synced.Account()}
	if cu := os.Getenv("SHMEM_CALLER_USER"); cu != "" && cu != names[0] {
		names = append(names, cu)
	}
	return names
}

func (c *collabCtx) isMe(name string) bool {
	for _, n := range c.me {
		if n != "" && n == name {
			return true
		}
	}
	return false
}

// ownProject is the shared project to write into: the flag, else this
// directory's. Never default, which no one else can read.
func (c *collabCtx) ownProject(flag string) (string, error) {
	p := flag
	if p == "" {
		cwd, _ := os.Getwd()
		p, _ = projects.ResolveProjectWithSource(cwd)
	}
	if p == "" || p == "default" || strings.Contains(p, "/") {
		return "", fmt.Errorf("nudges travel through one of your shared projects: run this in a project directory, or pass --project NAME")
	}
	return p, nil
}

// threadProject is one of my own projects the thread already uses.
func (c *collabCtx) threadProject(t collab.Thread) (string, error) {
	for _, f := range append([]types.Fact{t.Root}, t.Replies...) {
		if c.isMe(collab.Author(f)) && f.Project != "" && f.Project != "default" && !strings.Contains(f.Project, "/") {
			return f.Project, nil
		}
	}
	return "", fmt.Errorf("pass --project NAME: one of your projects the teammate can read")
}

func (c *collabCtx) write(content, project string, meta map[string]string) (string, error) {
	f := types.Fact{
		ID:          types.NewFactID(),
		Content:     content,
		Source:      types.SourceUser,
		CallerUser:  os.Getenv("SHMEM_CALLER_USER"),
		CallerAgent: "shmem-nudge",
		Project:     project,
		Metadata:    meta,
	}
	// InsertFact pushes before it returns (when the remote answers), so
	// the teammate's next pull finds it.
	id, err := c.synced.InsertFact(f)
	if err != nil {
		return "", err
	}
	return string(id), nil
}

func (c *collabCtx) threadLine(t collab.Thread) string {
	state := "open"
	if t.Resolved() {
		state = "resolved"
	} else if w := t.AwaitingFrom(); len(w) > 0 {
		waiting := false
		for _, n := range w {
			waiting = waiting || c.isMe(n)
		}
		if waiting {
			state = "waiting on you"
		} else {
			state = "waiting on " + strings.Join(w, ", ")
		}
	}
	kind := t.Root.Metadata[collab.MetaKind]
	return fmt.Sprintf("%s  %-8s %-18s %s → %s: %s  (%d %s)", short(t.Root.ID), kind, "["+state+"]",
		collab.Author(t.Root), t.Root.Metadata[collab.MetaTo], collab.Snippet(t.Root.Content, 90),
		len(t.Replies), plural(len(t.Replies), "follow-up", "follow-ups"))
}

func findCollab(threads []collab.Thread, id string) (types.Fact, collab.Thread, error) {
	var hits []types.Fact
	var ts []collab.Thread
	for _, t := range threads {
		for _, f := range append([]types.Fact{t.Root}, t.Replies...) {
			if strings.HasPrefix(string(f.ID), id) {
				hits = append(hits, f)
				ts = append(ts, t)
			}
		}
	}
	switch len(hits) {
	case 0:
		return types.Fact{}, collab.Thread{}, fmt.Errorf("no nudge or conflict %q on this machine (try `shmem nudge list`)", id)
	case 1:
		return hits[0], ts[0], nil
	}
	return types.Fact{}, collab.Thread{}, fmt.Errorf("%q matches %d nudges: give more of the id", id, len(hits))
}

func short(id types.FactID) string {
	if len(id) > 8 {
		return string(id[:8])
	}
	return string(id)
}

// runCollabSweep runs the collab sweep after a pull: best effort, and
// silent, since it usually runs in a detached background pull.
func runCollabSweep(memDB *db.MemoryDB, synced *sync.SyncedMemoryDB) {
	if os.Getenv("SHMEM_COLLAB") == "off" || synced == nil || synced.Account() == "" {
		return
	}
	var check collab.Checker
	if model, err := llm.NewQALLMFromEnv(); err == nil {
		check = collab.LLMChecker(model)
	}
	write := func(f types.Fact) error {
		f.CallerUser = os.Getenv("SHMEM_CALLER_USER")
		f.CallerAgent = "shmem-collab"
		_, err := synced.InsertFact(f)
		return err
	}
	_, _ = collab.Sweep(memDB, collabNames(synced), check, write)
}
