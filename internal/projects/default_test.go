package projects

import (
	"reflect"
	"testing"
)

func TestDefaultProjectNames(t *testing.T) {
	for _, tc := range []struct {
		name               string
		isDefault          bool
		display, storageAs string
	}{
		{"", true, "default", ""},
		{"default", true, "default", ""},
		{"alpha", false, "alpha", "alpha"},
		{"alice/team", false, "alice/team", "alice/team"},
	} {
		if got := IsDefault(tc.name); got != tc.isDefault {
			t.Errorf("IsDefault(%q) = %v, want %v", tc.name, got, tc.isDefault)
		}
		if got := DisplayName(tc.name); got != tc.display {
			t.Errorf("DisplayName(%q) = %q, want %q", tc.name, got, tc.display)
		}
		if got := StorageTag(tc.name); got != tc.storageAs {
			t.Errorf("StorageTag(%q) = %q, want %q", tc.name, got, tc.storageAs)
		}
	}
}

func TestFoldCounts(t *testing.T) {
	in := map[string]int{"": 2, "default": 1, "alpha": 3, "empty": 0}
	got := FoldCounts(in)
	want := map[string]int{"default": 3, "alpha": 3}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("FoldCounts = %v, want %v", got, want)
	}
	if in[""] != 2 || len(in) != 4 {
		t.Errorf("FoldCounts changed its input: %v", in)
	}
	if got := FoldCounts(nil); len(got) != 0 {
		t.Errorf("FoldCounts(nil) = %v, want empty", got)
	}
}

func TestShareTargetError(t *testing.T) {
	for _, name := range []string{"", "default"} {
		if err := ShareTargetError(name); err == nil {
			t.Errorf("ShareTargetError(%q) = nil, want a refusal", name)
		}
	}
	for _, name := range []string{"alpha", "dan/team", "defaults"} {
		if err := ShareTargetError(name); err != nil {
			t.Errorf("ShareTargetError(%q) = %v, want nil", name, err)
		}
	}
}
