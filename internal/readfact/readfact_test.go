package readfact

import (
	"testing"

	"github.com/second-moment-ai/shmem/internal/types"
)

func TestLabel(t *testing.T) {
	m := Label(nil)
	if !IsRead(m) || m["shmem_kind"] != "read" {
		t.Fatalf("Label(nil) = %v, not a read", m)
	}
	// kind is the user's key: a fact a user tagged kind=read is not a read.
	if IsRead(map[string]string{"kind": "read"}) {
		t.Fatal("a user's kind=read is not a read")
	}
	if IsRead(map[string]string{"kind": "share-event"}) {
		t.Fatal("a share event is not a read")
	}
}

// Only a filter on the label's own key turns the default exclusion off.
func TestExcluded(t *testing.T) {
	for _, tc := range []struct {
		meta types.MetaFilter
		off  bool
	}{
		{nil, false},
		{types.MetaFilter{"kind": {"read"}}, false},
		{types.MetaFilter{"branch": {"dev"}}, false},
		{types.MetaFilter{"shmem_kind": {"read"}}, true},
	} {
		got := Excluded(tc.meta)
		if off := got.IsZero(); off != tc.off {
			t.Errorf("Excluded(%v) = %v, want off=%v", tc.meta, got, tc.off)
		}
	}
}
