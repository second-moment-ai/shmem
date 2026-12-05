package remotedb

import (
	"context"
	"fmt"
	"regexp"
	"strings"
)

// sharedProjectRe extracts "owner/name" refs from the
// list_shared_projects text listing.
var sharedProjectRe = regexp.MustCompile(`(?m)^\s*(\S+/\S+) \(group=`)

// IncompleteListingFormat is the line the server appends to a
// list_shared_projects listing when it could not read some projects
// (its argument is how many). Older clients ignore it.
const IncompleteListingFormat = "Listing incomplete: %d project(s) could not be read."

// ListSharedProjects returns the cross-user project refs (owner/name)
// shared with the authenticated user via their groups.
func (r *RemoteMemoryDB) ListSharedProjects(ctx context.Context) ([]string, error) {
	refs, _, err := r.ListSharedProjectsComplete(ctx)
	return refs, err
}

// ListSharedProjectsComplete is ListSharedProjects plus whether the
// listing is complete. Only a complete listing may be read as "a space
// missing from here is no longer readable"; the server marks a listing
// incomplete when it could not read some projects.
func (r *RemoteMemoryDB) ListSharedProjectsComplete(ctx context.Context) (refs []string, complete bool, err error) {
	text, err := r.CallTool(ctx, "list_shared_projects", nil)
	if err != nil {
		return nil, false, err
	}
	refs, err = parseSharedProjects(text)
	if err != nil {
		return nil, false, err
	}
	return refs, !strings.Contains(text, "Listing incomplete:"), nil
}

// ParseSharedProjects reads a list_shared_projects answer fetched by
// another route (the dashboard's, through shareclient): the refs it lists.
func ParseSharedProjects(text string) ([]string, error) { return parseSharedProjects(text) }

// parseSharedProjects reads the list_shared_projects text. An empty
// result must be the server's affirmative "nothing shared" answer: the
// sweep drops local copies of every space missing from this list, so a
// listing it cannot parse (say, reworded output from a newer server)
// is an error, never "access to everything was revoked".
func parseSharedProjects(text string) ([]string, error) {
	var out []string
	for _, m := range sharedProjectRe.FindAllStringSubmatch(text, -1) {
		out = append(out, m[1])
	}
	if len(out) == 0 {
		t := strings.TrimSpace(text)
		if !strings.HasPrefix(t, "No shared projects") && !strings.HasPrefix(t, "No projects shared with you") {
			return nil, fmt.Errorf("unrecognized list_shared_projects response: %.120q", t)
		}
	}
	return out, nil
}
