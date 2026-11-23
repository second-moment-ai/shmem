package cli

import (
	"reflect"
	"testing"

	"github.com/second-moment-ai/shmem/internal/types"
)

// The no---from default must migrate ONLY the current author stamp:
// replicas that predate the `via` marker classify as locally-authored
// (#455), so a blanket "every owner but the target" default could
// rewrite a teammate's facts as ours.
func TestDefaultMigrateSources_OnlyCurrentStamp(t *testing.T) {
	counts := map[string]int{
		"dan@secondmoment.ai": 8,    // target — untouched
		"alice@laptop":        6000, // this machine's stamp
		"bob":                 9000, // teammate's pre-via replicas
		"":                    300,  // unattributed legacy facts
	}
	sources, skipped := defaultMigrateSources(counts, "dan@secondmoment.ai", "alice@laptop")
	if !reflect.DeepEqual(sources, []string{"alice@laptop"}) {
		t.Errorf("sources = %v, want only the author stamp", sources)
	}
	if !reflect.DeepEqual(skipped, []string{"", "bob"}) {
		t.Errorf("skipped = %v, want the teammate and unattributed owners", skipped)
	}
}

// An unset author stamp must select nothing — never fall back to
// migrating whatever owners happen to be present.
func TestDefaultMigrateSources_NoStampSelectsNothing(t *testing.T) {
	counts := map[string]int{"bob": 5, "": 2}
	sources, skipped := defaultMigrateSources(counts, "dan@secondmoment.ai", "")
	if len(sources) != 0 {
		t.Errorf("sources = %v, want none with no author stamp", sources)
	}
	if len(skipped) != 2 {
		t.Errorf("skipped = %v, want both owners listed", skipped)
	}
}

// --mine must match a fact under either owner spelling: the account
// (write-time stamping / backfill) or the device-qualified author stamp
// (older facts, local-only mode). Regression: write-time stamping made
// account-owned facts vanish from --mine, which compared against the
// stamp only.
func TestOwnedByMe_AcceptsAccountAndStamp(t *testing.T) {
	s := scopingFlags{CallerUser: "alice@laptop", Account: "alice"}
	if !s.ownedByMe(types.Fact{OwnerUser: "alice"}) {
		t.Error("account-owned fact should match --mine")
	}
	if !s.ownedByMe(types.Fact{OwnerUser: "alice@laptop"}) {
		t.Error("stamp-owned fact should match --mine")
	}
	if s.ownedByMe(types.Fact{OwnerUser: "bob"}) {
		t.Error("someone else's fact must not match --mine")
	}
	if s.ownedByMe(types.Fact{OwnerUser: ""}) {
		t.Error("ownerless fact must not match --mine")
	}

	// No cached account: stamp-only matching (the old behavior).
	s = scopingFlags{CallerUser: "alice@laptop"}
	if s.ownedByMe(types.Fact{OwnerUser: "alice"}) {
		t.Error("without a cached account the bare name must not match")
	}
}

// This account's own pulled memory is a replica but not another
// account's, so it isn't counted as one.
func TestOthersReplicas(t *testing.T) {
	replicas := map[string]int{"alice@example.com": 40, "bob@example.com": 3}
	if n := othersReplicas(replicas, "alice@example.com"); n != 3 {
		t.Errorf("othersReplicas = %d, want 3", n)
	}
}
