package remotedb

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
)

// GroupMembers returns the members of a group the authenticated user
// owns or belongs to, parsed from the members_of_group text listing.
// Pending invitations are not members and are left out.
func (r *RemoteMemoryDB) GroupMembers(ctx context.Context, group string) ([]string, error) {
	text, err := r.CallTool(ctx, "members_of_group", map[string]any{"group": group})
	if err != nil {
		return nil, err
	}
	return parseGroupMembers(text)
}

// parseGroupMembers reads the members_of_group listing: a "Members:"
// header, one indented member per line, then an optional "Pending:"
// section. A listing without the header is an error, never "no
// members" — a reworded response must not read as an empty group.
func parseGroupMembers(text string) ([]string, error) {
	var out []string
	inMembers, sawHeader := false, false
	for _, line := range strings.Split(text, "\n") {
		trimmed := strings.TrimSpace(line)
		switch {
		case trimmed == "Members:":
			inMembers, sawHeader = true, true
		case strings.HasSuffix(trimmed, ":") && !strings.HasPrefix(line, " "):
			inMembers = false
		case inMembers && trimmed != "":
			out = append(out, trimmed)
		}
	}
	if !sawHeader {
		return nil, fmt.Errorf("unrecognized members_of_group response: %.120q", strings.TrimSpace(text))
	}
	return out, nil
}

// sharedGrantRe extracts "owner/name" and its group from one
// list_shared_projects line: "  owner/name (group=g, perms=rw)".
var sharedGrantRe = regexp.MustCompile(`(?m)^\s*(\S+/\S+) \(group=([^,)]+)`)

// SharedProjectGroups maps each cross-user project shared with the
// authenticated user to the groups that grant it — the groups whose
// members can read that space. complete is false when the server
// flagged the listing partial (some projects unreadable): a ref missing
// from an incomplete listing is unknown, not ungranted.
func (r *RemoteMemoryDB) SharedProjectGroups(ctx context.Context) (groups map[string][]string, complete bool, err error) {
	text, err := r.CallTool(ctx, "list_shared_projects", nil)
	if err != nil {
		return nil, false, err
	}
	return parseSharedProjectGroups(text)
}

func parseSharedProjectGroups(text string) (groups map[string][]string, complete bool, err error) {
	if _, err := parseSharedProjects(text); err != nil {
		return nil, false, err
	}
	groups = map[string][]string{}
	for _, m := range sharedGrantRe.FindAllStringSubmatch(text, -1) {
		groups[m[1]] = append(groups[m[1]], m[2])
	}
	return groups, !strings.Contains(text, "Listing incomplete:"), nil
}

// projectGrantRe extracts a grant's group from a project_info listing
// line: "  shared: group=owner/name perms=rw".
var projectGrantRe = regexp.MustCompile(`(?m)^\s*shared: group=(\S+)`)

// ProjectGroups returns the groups granted access to one of the
// authenticated user's own projects, from the server's project_info. A
// project the server has never seen has no grants: that answer is
// (nil, nil), distinct from a failed call.
func (r *RemoteMemoryDB) ProjectGroups(ctx context.Context, project string) ([]string, error) {
	text, err := r.CallTool(ctx, "project_info", map[string]any{"name": project})
	if err != nil {
		if strings.Contains(err.Error(), fmt.Sprintf("project %q not found", project)) {
			return nil, nil
		}
		return nil, err
	}
	var out []string
	for _, m := range projectGrantRe.FindAllStringSubmatch(text, -1) {
		out = append(out, m[1])
	}
	return out, nil
}

// People returns the display names the server knows for the
// authenticated user and the people in their groups, by account. An
// account without a name is left out. A server too old to have the
// people tool answers with an error.
func (r *RemoteMemoryDB) People(ctx context.Context) (map[string]string, error) {
	text, err := r.CallTool(ctx, "people", nil)
	if err != nil {
		return nil, err
	}
	return parsePeople(text)
}

// parsePeople reads the people tool's JSON answer.
func parsePeople(text string) (map[string]string, error) {
	var resp struct {
		People []struct {
			Account string `json:"account"`
			Name    string `json:"name"`
		} `json:"people"`
	}
	if err := json.Unmarshal([]byte(text), &resp); err != nil {
		return nil, fmt.Errorf("unrecognized people response: %.120q", strings.TrimSpace(text))
	}
	out := make(map[string]string, len(resp.People))
	for _, p := range resp.People {
		if p.Account != "" && p.Name != "" {
			out[p.Account] = p.Name
		}
	}
	return out, nil
}
