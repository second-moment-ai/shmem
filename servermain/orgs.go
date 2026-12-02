package servermain

import (
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"text/tabwriter"

	"github.com/second-moment-ai/shmem/internal/orgs"
)

const orgsUsage = `usage:
  shmem-mcp orgs                               list organizations, their admins and member counts
  shmem-mcp orgs role <org> <account> <role>   set an account's role (admin or member) in an organization
  shmem-mcp orgs create <slug> <admin> [name]  create an organization with <admin> as its first admin
  shmem-mcp orgs map <org> <provider-org-id>   place accounts whose sign-in carries this org_id in <org> ("" clears)
  shmem-mcp orgs name <org> <name>             set an organization's display name

Every server has a default organization, holding every account no other
organization lists. It starts with no admin: name one with
"shmem-mcp orgs role <default-org> <account> admin". Admins then manage
members from the shmem CLI (shmem org) or their agent.`

// runOrgs is the orgs subcommand: the server operator's view of
// orgs.json under root. It is how a server gets its first admin, and
// how an organization is tied to one at the identity provider.
func runOrgs(w io.Writer, root string, multi bool, args []string) error {
	if err := sameOwner(root); err != nil {
		return err
	}
	s := orgs.Open(root)
	switch {
	case len(args) == 0:
		return listOrgs(w, s)
	case args[0] == "role" && len(args) == 4:
		role, err := orgs.ParseRole(args[3])
		if err != nil {
			return err
		}
		if err := s.SetRole(args[1], "", args[2], role); err != nil {
			return err
		}
		fmt.Fprintf(w, "%s is now %s in %s.\n", args[2], role, args[1])
		return nil
	case args[0] == "create" && (len(args) == 3 || len(args) == 4):
		if !multi {
			return fmt.Errorf("%w: this build of shmem-mcp does not create more", orgs.ErrSingleOrg)
		}
		name := ""
		if len(args) == 4 {
			name = args[3]
		}
		keys, err := keysAccounts(root)
		if err != nil {
			return err
		}
		taken := func(n string) bool { _, ok := keys[n]; return ok }
		if err := s.Create(args[1], name, args[2], taken); err != nil {
			return err
		}
		fmt.Fprintf(w, "Created %s with %s as its admin.\n", args[1], args[2])
		return nil
	case args[0] == "map" && len(args) == 3:
		if err := s.SetIDPOrg(args[1], args[2]); err != nil {
			return err
		}
		if strings.TrimSpace(args[2]) == "" {
			fmt.Fprintf(w, "%s is no longer tied to an organization at the identity provider.\n", args[1])
		} else {
			fmt.Fprintf(w, "Accounts signing in to %s at the identity provider now belong to %s, and leave it when they no longer do.\n", args[2], args[1])
		}
		return nil
	case args[0] == "name" && len(args) == 3:
		if err := s.SetName(args[1], args[2]); err != nil {
			return err
		}
		fmt.Fprintf(w, "%s is now named %q.\n", args[1], args[2])
		return nil
	}
	return errors.New(orgsUsage)
}

func listOrgs(w io.Writer, s *orgs.Store) error {
	slugs, err := s.Slugs()
	if err != nil {
		return err
	}
	def, _ := s.Default()
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "ORG\tNAME\tMEMBERS\tADMINS\tPROVIDER ORG\tINVITES")
	for _, slug := range slugs {
		o, err := s.Get(slug)
		if err != nil {
			return err
		}
		members := fmt.Sprint(len(o.Members))
		if slug == def {
			members = "everyone else"
		}
		admins := o.Admins()
		sort.Strings(admins)
		adminText := strings.Join(admins, ",")
		if adminText == "" {
			adminText = "(none)"
		}
		idp := o.IDPOrg
		if idp == "" {
			idp = "-"
		}
		label := slug
		if slug == def {
			label += " (default)"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%d\n", label, o.Name, members, adminText, idp, len(o.Invites))
	}
	return tw.Flush()
}
