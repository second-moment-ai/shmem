package servermain

import (
	"errors"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"

	"github.com/second-moment-ai/shmem/serverauth/accountdelete"
)

const deleteUsage = `usage: shmem-mcp accounts delete <account|email> [--dry-run | --yes]

Deletes an account and everything this server holds for it: its keys in
keys.json, its sign-ins in auth.db, the groups it owns (and the grants
other accounts' projects give them), its membership and invitations in
other groups, and its data root with every project in it.

Without --yes it only lists what would be deleted (as --dry-run does).
Run it as the server's user, with the same SHMEM_ROOT; it is safe while
the server runs. The server stops accepting the account's keys within
seconds. Backups and copies clients pulled to their own machines are not
touched.`

func deleteAccount(w io.Writer, root string, args []string) error {
	var ref string
	var yes, dryRun bool
	for _, a := range args {
		switch a {
		case "--yes", "-y":
			yes = true
		case "--dry-run", "-n":
			dryRun = true
		default:
			if strings.HasPrefix(a, "-") || ref != "" {
				return errors.New(deleteUsage)
			}
			ref = a
		}
	}
	if ref == "" || (yes && dryRun) {
		return errors.New(deleteUsage)
	}
	db, err := openAccounts(root)
	if err != nil {
		return err
	}
	defer db.Close()
	srv := accountdelete.Server{Root: root, Accounts: db}
	plan, err := srv.Plan(ref)
	if err != nil {
		return err
	}
	printPlan(w, plan)
	if !yes {
		fmt.Fprintf(w, "\nDry run: nothing was deleted. To delete all of the above:\n  shmem-mcp accounts delete %s --yes\n", plan.Account)
		return nil
	}
	res, err := srv.Execute(plan)
	fmt.Fprintln(w)
	printResult(w, res)
	if err != nil {
		return fmt.Errorf("deletion stopped part-way (run the same command again to finish): %w", err)
	}
	fmt.Fprintf(w, "Account %s deleted.\n", res.Account)
	return nil
}

func printPlan(w io.Writer, p accountdelete.Plan) {
	fmt.Fprintf(w, "Account %s\n\n", p.Account)
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintf(tw, "  keys.json keys\t%d\n", p.Keys)
	fmt.Fprintf(tw, "  sign-ins (auth.db)\t%s\n", listOrNone(p.SignIns))
	if len(p.Roots) == 0 {
		fmt.Fprintf(tw, "  data root\tnone known\n")
	}
	for _, r := range p.Roots {
		if r.Exists {
			fmt.Fprintf(tw, "  data root\t%s (%d files, %s)\n", r.Path, r.Files, humanBytes(r.Bytes))
		} else {
			fmt.Fprintf(tw, "  data root\t%s (already gone)\n", r.Path)
		}
	}
	fmt.Fprintf(tw, "  groups it owns (deleted)\t%s\n", listOrNone(p.Groups.Owned))
	fmt.Fprintf(tw, "  groups it leaves\t%s\n", listOrNone(p.Groups.Member))
	fmt.Fprintf(tw, "  invitations withdrawn\t%s\n", listOrNone(p.Groups.Pending))
	if len(p.Grants) == 0 {
		fmt.Fprintf(tw, "  grants on others' projects\tnone\n")
	}
	for _, g := range p.Grants {
		fmt.Fprintf(tw, "  grant removed\t%s/%s → %s\n", g.Owner, g.Project, strings.Join(g.Groups, ", "))
	}
	tw.Flush()
}

func printResult(w io.Writer, r accountdelete.Result) {
	fmt.Fprintf(w, "Revoked %d key(s), removed %d sign-in(s).\n", r.KeysRevoked, r.SignIns)
	fmt.Fprintf(w, "Deleted %d group(s), left %d, withdrew %d invitation(s), removed grants on %d project(s).\n",
		len(r.Groups.Owned), len(r.Groups.Member), len(r.Groups.Pending), len(r.Grants))
	for _, root := range r.RootsDeleted {
		fmt.Fprintf(w, "Deleted data root %s.\n", root)
	}
}

func listOrNone(s []string) string {
	if len(s) == 0 {
		return "none"
	}
	return strings.Join(s, ", ")
}

func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}
