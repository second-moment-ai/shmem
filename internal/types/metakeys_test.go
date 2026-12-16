package types

import (
	"errors"
	"maps"
	"strings"
	"testing"
)

func TestCheckClientMetaKeys(t *testing.T) {
	for _, ok := range []map[string]string{nil, {}, {"kind": "read", "branch": "dev", "shmem": "x", "my_shmem_key": "y"}} {
		if err := CheckClientMetaKeys(ok); err != nil {
			t.Errorf("%v: %v", ok, err)
		}
	}
	err := CheckClientMetaKeys(map[string]string{"kind": "read", "shmem_kind": "read", "shmem_x": "1"})
	if !errors.Is(err, ErrReservedMetaKey) || !strings.Contains(err.Error(), "shmem_kind, shmem_x") {
		t.Errorf("err = %v, want ErrReservedMetaKey naming both keys", err)
	}
}

// Phase 1 of moving kind=share-event, edited_from and capture to shmem_
// names: readers accept either name and prefer the new one's value;
// writers set both, leaving an old key the fact already holds as it is.
func TestLegacyMetaKeys(t *testing.T) {
	for _, c := range []struct {
		meta map[string]string
		want bool
	}{
		{map[string]string{"kind": "share-event"}, true},       // written up to v0.3.52
		{map[string]string{"shmem_kind": "share-event"}, true}, // written once the old name is dropped
		{map[string]string{"kind": "share-event", "shmem_kind": "share-event"}, true},
		{map[string]string{"kind": "note"}, false},
		{map[string]string{"shmem_kind": "read"}, false},
		{nil, false},
	} {
		if got := IsShareEvent(c.meta); got != c.want {
			t.Errorf("IsShareEvent(%v) = %v, want %v", c.meta, got, c.want)
		}
	}

	for _, c := range []struct {
		meta            map[string]string
		edited, capture string
	}{
		{map[string]string{"edited_from": "a", "capture": "x"}, "a", "x"},
		{map[string]string{"shmem_edited_from": "b", "shmem_capture": "y"}, "b", "y"},
		{map[string]string{"edited_from": "a", "shmem_edited_from": "b", "capture": "x", "shmem_capture": "y"}, "b", "y"},
		{nil, "", ""},
	} {
		if got := EditedFrom(c.meta); got != c.edited {
			t.Errorf("EditedFrom(%v) = %q, want %q", c.meta, got, c.edited)
		}
		if got := Capture(c.meta); got != c.capture {
			t.Errorf("Capture(%v) = %q, want %q", c.meta, got, c.capture)
		}
	}

	meta := map[string]string{}
	MarkShareEvent(meta)
	SetEditedFrom(meta, "f1")
	SetCapture(meta, "add_memory")
	want := map[string]string{
		"shmem_kind": "share-event", "kind": "share-event",
		"shmem_edited_from": "f1", "edited_from": "f1",
		"shmem_capture": "add_memory", "capture": "add_memory",
	}
	if !maps.Equal(meta, want) {
		t.Errorf("written = %v, want %v", meta, want)
	}
	user := map[string]string{"capture": "voice memo"}
	SetCapture(user, "add_memory")
	if user["capture"] != "voice memo" || user["shmem_capture"] != "add_memory" {
		t.Errorf("SetCapture over a user's capture key = %v, want it kept and shmem_capture set", user)
	}
}
