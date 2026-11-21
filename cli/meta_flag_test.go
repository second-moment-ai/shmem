package cli

import (
	"fmt"
	"testing"
)

func TestParseMetaFlags(t *testing.T) {
	m, err := parseMetaFlags([]string{"branch=dev", "thread=t1", "thread=t2", "note=a=b"})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := fmt.Sprint(m["branch"], m["thread"], m["note"]), "[dev] [t1 t2] [a=b]"; got != want {
		t.Errorf("got %s, want %s", got, want)
	}
	if m, err := parseMetaFlags(nil); err != nil || m != nil {
		t.Errorf("no flags: got %v, %v; want no filter", m, err)
	}
	for _, bad := range []string{"branch", "=dev"} {
		if _, err := parseMetaFlags([]string{bad}); err == nil {
			t.Errorf("parseMetaFlags(%q) = nil error, want one", bad)
		}
	}
}
