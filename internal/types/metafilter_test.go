package types

import (
	"fmt"
	"testing"
)

func TestMetaFilter_Matches(t *testing.T) {
	meta := map[string]string{"branch": "dev", "thread": "t1"}
	cases := []struct {
		f    MetaFilter
		want bool
	}{
		{nil, true},
		{MetaFilter{"branch": {"dev"}}, true},
		{MetaFilter{"branch": {"main", "dev"}}, true},
		{MetaFilter{"branch": {"main"}}, false},
		{MetaFilter{"branch": {"dev"}, "thread": {"t1"}}, true},
		{MetaFilter{"branch": {"dev"}, "thread": {"t2"}}, false},
		{MetaFilter{"user": {"alice"}}, false},
	}
	for _, c := range cases {
		if got := c.f.Matches(meta); got != c.want {
			t.Errorf("%v.Matches = %v, want %v", c.f, got, c.want)
		}
	}
}

func TestMetaFilter_Validate(t *testing.T) {
	for _, bad := range []MetaFilter{
		{"": {"x"}},
		{`a"b`: {"x"}},
		{`a\b`: {"x"}},
		{"branch": {}},
	} {
		if err := bad.Validate(); err == nil {
			t.Errorf("Validate(%v) = nil, want an error", bad)
		}
	}
	if err := (MetaFilter{"a.b": {"x"}, "branch": {"dev", ""}}).Validate(); err != nil {
		t.Errorf("Validate: %v", err)
	}
}

func TestMetaFilter_SQL(t *testing.T) {
	cond, args := MetaFilter{"thread": {"t1", "t2"}, "branch": {"dev"}}.SQL("metadata")
	const x = `json_extract(CASE WHEN json_valid(metadata) THEN metadata END, '$."%s"')`
	if want := fmt.Sprintf(x, "branch") + " IN (?) AND " + fmt.Sprintf(x, "thread") + " IN (?,?)"; cond != want {
		t.Errorf("cond = %q, want %q", cond, want)
	}
	if got, want := fmt.Sprint(args), `[dev t1 t2]`; got != want {
		t.Errorf("args = %s, want %s", got, want)
	}
}
