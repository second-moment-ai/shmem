package store

import (
	"testing"

	"github.com/second-moment-ai/shmem/internal/types"
)

// AccountWide admits a fact with no via marker only when it is owned by
// no one or by one of me, as sync.OwnFact judges it: a teammate's
// replica from before the via marker never joins every project scope.
func TestAccountWide(t *testing.T) {
	const account, stamp = "dana@example.com", "dana@laptop"
	via := map[string]string{ViaKey: ViaPull}
	cases := []struct {
		name string
		f    types.Fact
		want bool
	}{
		{"unowned, no project", types.Fact{}, true},
		{"own stamp", types.Fact{OwnerUser: stamp}, true},
		{"own account, default project", types.Fact{OwnerUser: account, Project: "default"}, true},
		{"in a project", types.Fact{OwnerUser: account, Project: "notes"}, false},
		{"share event", types.Fact{Metadata: map[string]string{"kind": "share-event"}}, false},
		{"own replica", types.Fact{OwnerUser: account, Metadata: via}, true},
		{"teammate's replica", types.Fact{OwnerUser: "bob@example.com", Metadata: via}, false},
		{"teammate's pre-marker replica", types.Fact{OwnerUser: "bob@example.com"}, false},
	}
	for _, c := range cases {
		if got := AccountWide(c.f, stamp, account); got != c.want {
			t.Errorf("%s: AccountWide = %v, want %v", c.name, got, c.want)
		}
	}
}
