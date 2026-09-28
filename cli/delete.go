package cli

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/second-moment-ai/shmem/internal/sharing"
)

func newDeleteCmd() *cobra.Command {
	var project string
	var stdin bool

	cmd := &cobra.Command{
		Use:   "delete [id...]",
		Short: "Delete facts by ID",
		Long: `Delete facts by ID. Accepts IDs as arguments or from stdin.

A fact in a shared space is first retracted from every space you can
write to, so its readers drop their copies on their next sync. A fact
still held by a space you can only read is kept, and the space's owner
has to remove it.

Examples:
  shmem delete abc123 def456
  shmem query --ids secret | shmem delete --stdin`,
		RunE: func(cmd *cobra.Command, args []string) error {
			var factIDs []string

			// Collect IDs from args
			factIDs = append(factIDs, args...)

			// Collect IDs from stdin
			if stdin {
				scanner := bufio.NewScanner(os.Stdin)
				for scanner.Scan() {
					id := strings.TrimSpace(scanner.Text())
					if id != "" {
						factIDs = append(factIDs, id)
					}
				}
				if err := scanner.Err(); err != nil {
					return fmt.Errorf("read stdin: %w", err)
				}
			}

			if len(factIDs) == 0 {
				return fmt.Errorf("no fact IDs provided")
			}

			_ = project // reserved for future scoping; ID-based delete works against unified DB

			// Delete through the sharing layer: a fact in a shared space
			// is retracted from every space you can write first, so the
			// space's audience drops their copies too. In hosted mode the
			// delete also reaches your server root.
			res, err := sharing.NewPublisher().Delete(factIDs)
			for _, id := range res.NotFound {
				fmt.Fprintf(os.Stderr, "warning: fact %s not found\n", id)
			}
			printDeleteResult(os.Stdout, os.Stderr, res)
			if err != nil {
				return err
			}
			fmt.Printf("Deleted %d of %d facts.\n", len(res.Deleted), len(factIDs))
			return nil
		},
	}

	cmd.Flags().StringVarP(&project, "project", "p", "", "Project name (default: current project)")
	cmd.Flags().BoolVar(&stdin, "stdin", false, "Read fact IDs from stdin (one per line)")

	return cmd
}

// printDeleteResult reports the retractions a delete performed and the
// facts it kept because a space you can only read still holds them.
func printDeleteResult(out, errOut io.Writer, res sharing.DeleteResult) {
	retracted, kept := res.Notes()
	for _, line := range retracted {
		fmt.Fprintln(out, line)
	}
	for _, line := range kept {
		fmt.Fprintln(errOut, "warning: "+line)
	}
}
