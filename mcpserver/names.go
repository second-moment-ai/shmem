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

// Person is one entry of the people tool's answer.
type Person struct {
	Account string `json:"account"`
	Name    string `json:"name,omitempty"`
}

// peopleVisibleTo lists the accounts user can already see through
// members_of_group: themselves, and the members and pending invitees of
// every group they own or belong to. It discloses nobody else. confirmed
// reports which of them have joined a group with user, or are user: only
// those are named, because an owner can invite any account, and an
// invitation must not reveal the name of someone who never accepted.
func peopleVisibleTo(user string) (accounts []string, confirmed map[string]bool, err error) {
	owned, member, _, err := permissions.ListGroupsForUser(serverRoot, user)
	if err != nil {
		return nil, nil, err
	}
	confirmed = map[string]bool{user: true}
	seen := map[string]bool{user: true}
	for _, g := range append(owned, member...) {
		members, pending, err := permissions.GetGroupMembers(serverRoot, user, g)
		if err != nil {
			continue // left or deleted between the two reads
		}
		for _, a := range members {
			confirmed[a], seen[a] = true, true
		}
		for _, a := range pending {
			seen[a] = true
		}
	}
	for a := range seen {
		accounts = append(accounts, a)
	}
	sort.Strings(accounts)
	return accounts, confirmed, nil
}

// people pairs each account with its display name, when one is known
// and named(account) allows it.
func people(names func(string) string, accounts []string, named func(string) bool) []Person {
	out := make([]Person, 0, len(accounts))
	for _, a := range accounts {
		p := Person{Account: a}
		if names != nil && named(a) {
			p.Name = names(a)
		}
		out = append(out, p)
	}
	return out
}

// jsonResult is a tool result holding v as JSON text.
func jsonResult(v any) (*mcp.CallToolResult, any, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, nil, err
	}
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(b)}}}, nil, nil
}

// namedRoster is members_of_group's answer when asked for names.
// Pending invitees are listed without names: see peopleVisibleTo.
func namedRoster(scope RequestScope, group string, members, pending []string) (*mcp.CallToolResult, any, error) {
	names := namesFor(scope)
	always := func(string) bool { return true }
	never := func(string) bool { return false }
	return jsonResult(struct {
		Group   string   `json:"group"`
		Members []Person `json:"members"`
		Pending []Person `json:"pending"`
	}{group, people(names, members, always), people(names, pending, never)})
}

// registerPeopleTool adds people, which a local server's sync uses to
// learn the display names it renders with.
func registerPeopleTool(server *mcp.Server) {
	addSharingTool(server,
		&mcp.Tool{
			Name:        "people",
			Annotations: annReadOnly,
			Description: "Use on multi-user servers to look up the display names of you and the people in your groups. Returns JSON: {\"people\": [{\"account\", \"name\"}]}; name is omitted when unknown, and for invitees who have not joined.",
		},
		func(_ context.Context, request *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
			scope := scopeFromRequest(request)
			if scope.User == "" {
				return nil, nil, fmt.Errorf("requires authenticated access")
			}
			accounts, confirmed, err := peopleVisibleTo(scope.User)
			if err != nil {
				return nil, nil, err
			}
			return jsonResult(struct {
				People []Person `json:"people"`
			}{people(namesFor(scope), accounts, func(a string) bool { return confirmed[a] })})
		},
	)
}
