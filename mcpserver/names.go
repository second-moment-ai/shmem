package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"sync/atomic"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/second-moment-ai/shmem/internal/permissions"
	"github.com/second-moment-ai/shmem/internal/sync"
	"github.com/second-moment-ai/shmem/serverauth/accountdb"
)

// accountNames is the hosted server's account database, the source of
// display names. Nil on a local server, or when auth.db failed to open.
var accountNames atomic.Pointer[accountdb.DB]

// namesFor returns how a request looks up a person's display name by
// account, or nil when no names are known. A hosted request reads the
// account database; a local one reads the names its sync last fetched
// from the remote (sync.CachedPeople), since it has no account database.
func namesFor(scope RequestScope) func(account string) string {
	if scope.User != "" {
		if db := accountNames.Load(); db != nil {
			return db.Name
		}
		return nil
	}
	if !localSyncEnabled.Load() {
		return nil
	}
	people := sync.CachedPeople("")
	if len(people) == 0 {
		return nil
	}
	return func(account string) string { return people[account] }
}

// shownName is how a person is named in tool output: their display name
// when one is known, else their account.
func shownName(names func(string) string, account string) string {
	if names != nil {
		if n := names(account); n != "" {
			return n
		}
	}
	return account
}

// Person is one entry of the people tool's answer.
type Person struct {
	Account string `json:"account"`
	Name    string `json:"name,omitempty"`
}

// peopleVisibleTo lists the accounts user can already see through
// members_of_group: themselves, and the members and pending invitees of
// every group they own or belong to. It discloses nobody else.
func peopleVisibleTo(user string) ([]string, error) {
	owned, member, _, err := permissions.ListGroupsForUser(serverRoot, user)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{user: true}
	for _, g := range append(owned, member...) {
		members, pending, err := permissions.GetGroupMembers(serverRoot, user, g)
		if err != nil {
			continue // left or deleted between the two reads
		}
		for _, a := range append(members, pending...) {
			seen[a] = true
		}
	}
	out := make([]string, 0, len(seen))
	for a := range seen {
		out = append(out, a)
	}
	sort.Strings(out)
	return out, nil
}

// registerPeopleTool adds people, which a local server's sync uses to
// learn the display names it renders with.
func registerPeopleTool(server *mcp.Server) {
	addSharingTool(server,
		&mcp.Tool{
			Name:        "people",
			Annotations: annReadOnly,
			Description: "Use on multi-user servers to look up the display names of you and the people in your groups. Returns JSON: {\"people\": [{\"account\", \"name\"}]}; name is omitted when unknown.",
		},
		func(_ context.Context, request *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
			scope := scopeFromRequest(request)
			if scope.User == "" {
				return nil, nil, fmt.Errorf("requires authenticated access")
			}
			accounts, err := peopleVisibleTo(scope.User)
			if err != nil {
				return nil, nil, err
			}
			names := namesFor(scope)
			out := struct {
				People []Person `json:"people"`
			}{People: make([]Person, 0, len(accounts))}
			for _, a := range accounts {
				p := Person{Account: a}
				if names != nil {
					p.Name = names(a)
				}
				out.People = append(out.People, p)
			}
			b, err := json.Marshal(out)
			if err != nil {
				return nil, nil, err
			}
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(b)}}}, nil, nil
		},
	)
}
