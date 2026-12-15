package cli

import (
	"fmt"
	"path/filepath"

	"github.com/spf13/cobra"

	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/types"
)

// newTraceCmd is `shmem trace <fact-id>`: a fact's place in its session's
// message tree (Claude Code captures only), for inspecting the tree. A
// prototype, hidden until the tree has a reader.
func newTraceCmd() *cobra.Command {
	var depth int
	var stats bool
	cmd := &cobra.Command{
		Use:    "trace <fact-id> | --stats",
		Short:  "Show the chain of captured messages leading to a fact, and its replies",
		Hidden: true,
		Args:   cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			dbPath := projects.DBPathOverride()
			if dbPath == "" {
				dbPath = projects.GetActiveDBPath()
			}
			s, err := store.Open(filepath.Join(dbPath, "facts"))
			if err != nil {
				return err
			}
			defer s.Close()
			out := cmd.OutOrStdout()
			if stats {
				n, p, err := s.TreeCoverage()
				if err != nil {
					return err
				}
				share := 0.0
				if n > 0 {
					share = 100 * float64(p) / float64(n)
				}
				fmt.Fprintf(out, "facts after each session's first: %d\nwith a captured parent:          %d (%.1f%%)\n", n, p, share)
				return nil
			}
			if len(args) != 1 {
				return fmt.Errorf("trace needs a fact id, or --stats")
			}
			id := types.FactID(args[0])
			chain, err := s.Thread(id, depth)
			if err != nil {
				return err
			}
			if len(chain) == 0 {
				fmt.Fprintf(out, "%s has no message id (not a Claude Code capture, or captured before message ids)\n", id)
				return nil
			}
			fmt.Fprintf(out, "session %s\n", chain[0].Session)
			for i, n := range chain {
				mark := " "
				if n.ID == id {
					mark = "*"
				}
				fmt.Fprintf(out, "%s %2d  %s  %-5s  %s  msg=%s", mark, i, n.ID, n.Source, n.Timestamp, n.MessageID)
				if n.ToolUseID != "" {
					fmt.Fprintf(out, " tool=%s", n.ToolUseID)
				}
				fmt.Fprintln(out)
			}
			kids, err := s.Children(id)
			if err != nil {
				return err
			}
			for _, k := range kids {
				n, err := s.Node(k)
				if err != nil || n == nil {
					continue
				}
				fmt.Fprintf(out, "  ->  %s  %-5s  %s  msg=%s\n", n.ID, n.Source, n.Timestamp, n.MessageID)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&stats, "stats", false, "Count the facts in the message tree and the share with a captured parent")
	cmd.Flags().IntVar(&depth, "depth", 0, "Most parents to walk (0: no limit)")
	return cmd
}
