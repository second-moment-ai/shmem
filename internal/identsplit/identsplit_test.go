package identsplit

import (
	"reflect"
	"testing"
)

func TestParts(t *testing.T) {
	for in, want := range map[string][]string{
		"fooBar":       {"foo", "bar"},
		"FooBarBaz":    {"foo", "bar", "baz"},
		"HTTPServer":   {"http", "server"},
		"parseHTTP":    {"parse", "http"},
		"v2Beta":       {"v2", "beta"},
		"foo":          nil,
		"FOO":          nil,
		"Foo":          nil,
		"d66cb90":      nil,
		"abc123":       nil,
		"getURLForID2": {"get", "url", "for", "id2"},
	} {
		if got := Parts(in); !reflect.DeepEqual(got, want) {
			t.Errorf("Parts(%q) = %v, want %v", in, got, want)
		}
	}
}

func TestSubtokens(t *testing.T) {
	got := Subtokens(`[Edit] src/fooBar.py {"oldString": "x", "file_path": "a"} fooBar again HTTPServer`)
	want := "foo bar old string http server"
	if got != want {
		t.Errorf("Subtokens = %q, want %q", got, want)
	}
	if got := Subtokens("plain words and snake_case/paths-only"); got != "" {
		t.Errorf("Subtokens of text with no case change = %q, want empty", got)
	}
}

func TestQueryPhrases(t *testing.T) {
	got := QueryPhrases("where is fooBar_id and plain_name or Thing set")
	want := map[string]string{"foobar_id": "foo bar id"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("QueryPhrases = %v, want %v", got, want)
	}
}

func TestParse(t *testing.T) {
	for in, want := range map[string]Setting{
		"":                {},
		"0":               {},
		"1":               {On: true, SubWeight: 1, Query: true},
		"sub=0.5":         {On: true, SubWeight: 0.5, Query: true},
		"sub=2,query=0":   {On: true, SubWeight: 2, Query: false},
		"sub=-1":          {},
		"bogus":           {},
		"sub=1,unknown=1": {},
	} {
		if got := Parse(in); got != want {
			t.Errorf("Parse(%q) = %+v, want %+v", in, got, want)
		}
	}
}
