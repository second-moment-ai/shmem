package remotedb

import (
	"fmt"
	"reflect"
	"testing"
)

func TestParseGroupMembers(t *testing.T) {
	got, err := parseGroupMembers("Group: alice/team\nMembers:\n  alice\n  dan@example.com\nPending:\n  jo")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"alice", "dan@example.com"}; !reflect.DeepEqual(got, want) {
		t.Errorf("members = %v, want %v (pending excluded)", got, want)
	}
	// A reworded listing must fail, not read as an empty group.
	if _, err := parseGroupMembers("alice, dan"); err == nil {
		t.Error("want an error for a listing without the Members: header")
	}
}

func TestSharedGrantAndProjectGrantPatterns(t *testing.T) {
	listing := "Projects shared with you:\n  alice/infra (group=alice/ops, perms=rw)\n  alice/infra (group=alice/all, perms=r)\n  jo/notes (group=jo/team, perms=r)"
	got, complete, err := parseSharedProjectGroups(listing)
	if err != nil || !complete {
		t.Fatalf("complete listing: complete=%v err=%v", complete, err)
	}
	want := map[string][]string{"alice/infra": {"alice/ops", "alice/all"}, "jo/notes": {"jo/team"}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("groups = %v, want %v", got, want)
	}
	if _, complete, _ := parseSharedProjectGroups(listing + "\n" + fmt.Sprintf(IncompleteListingFormat, 2)); complete {
		t.Error("a listing the server marked incomplete must not read as complete")
	}

	info := "Project: team-notes\n  shared: group=alice/team perms=rw\n  shared: group=dan/readers perms=r"
	var groups []string
	for _, m := range projectGrantRe.FindAllStringSubmatch(info, -1) {
		groups = append(groups, m[1])
	}
	if want := []string{"alice/team", "dan/readers"}; !reflect.DeepEqual(groups, want) {
		t.Errorf("project groups = %v, want %v", groups, want)
	}
}

func TestParsePeople(t *testing.T) {
	got, err := parsePeople(`{"people":[{"account":"a@x","name":"Ann"},{"account":"b@x"}]}`)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got["a@x"] != "Ann" {
		t.Errorf("parsePeople = %v, want only the named account", got)
	}
	if _, err := parsePeople("Unknown tool: people"); err == nil {
		t.Error("non-JSON answer parsed")
	}
}
