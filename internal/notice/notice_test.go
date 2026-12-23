package notice

import (
	"strings"
	"testing"
	"time"
)

var now = time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)

func TestCleanDropsMalformed(t *testing.T) {
	in := []Notice{
		{ID: "ok", Text: "fine"},
		{ID: "", Text: "no id"},
		{ID: "Bad ID", Text: "bad id"},
		{ID: "ok", Text: "duplicate id"},
		{ID: "sev", Severity: "urgent", Text: "unknown severity"},
		{ID: "aff", Affects: "before v1", Text: "bad affects"},
		{ID: "old", Expires: now.Add(-time.Minute), Text: "expired"},
		{ID: "blank", Text: " \n\t "},
	}
	got := Clean(in, "shmem.example", now)
	if len(got) != 1 || got[0].ID != "ok" || got[0].Severity != Info {
		t.Fatalf("Clean = %+v, want only ok, as info", got)
	}
}

func TestCleanCapsCount(t *testing.T) {
	var in []Notice
	for _, id := range []string{"a", "b", "c", "d", "e", "f", "g"} {
		in = append(in, Notice{ID: id, Text: id})
	}
	if got := Clean(in, "", now); len(got) != MaxNotices {
		t.Errorf("Clean kept %d, want %d", len(got), MaxNotices)
	}
}

func TestCleanFlattensText(t *testing.T) {
	in := []Notice{{ID: "x", Text: "line one\n\x1b[31mred\x1b[0m\u202eevil\u200b  end"}}
	got := Clean(in, "", now)[0].Text
	for _, bad := range []string{"\n", "\x1b", "\u202e", "\u200b", "  "} {
		if strings.Contains(got, bad) {
			t.Errorf("text %q still contains %q", got, bad)
		}
	}
	if !strings.HasPrefix(got, "line one [31mred") {
		t.Errorf("text = %q", got)
	}
}

func TestCleanCapsText(t *testing.T) {
	got := Clean([]Notice{{ID: "x", Text: strings.Repeat("é", MaxText+50)}}, "", now)[0].Text
	if n := len([]rune(got)); n != MaxText+1 || !strings.HasSuffix(got, "…") {
		t.Errorf("capped text has %d runes (%q…), want %d ending in an ellipsis", n, got[:10], MaxText+1)
	}
}

func TestCleanURLs(t *testing.T) {
	for _, tc := range []struct {
		url, host string
		keep      bool
	}{
		{"https://shmem.example/docs/x", "shmem.example", true},
		{"https://SHMEM.example/docs/x", "shmem.example", true},
		{"https://evil.example/x", "shmem.example", false},
		{"http://shmem.example/x", "shmem.example", false},
		{"https://user@shmem.example/x", "shmem.example", false},
		{"https://shmem.example/a b", "shmem.example", false},
		{"javascript:alert(1)", "shmem.example", false},
		{"https://anything.example/x", "", true}, // the server's own pass
	} {
		got := Clean([]Notice{{ID: "x", Text: "t", URL: tc.url}}, tc.host, now)
		if len(got) != 1 {
			t.Fatalf("%s: notice dropped; a bad URL must cost only the URL", tc.url)
		}
		if kept := got[0].URL != ""; kept != tc.keep {
			t.Errorf("%s on %q: kept = %v, want %v", tc.url, tc.host, kept, tc.keep)
		}
	}
}

func TestApplies(t *testing.T) {
	for _, tc := range []struct {
		affects, version string
		want             bool
	}{
		{"", "v0.3.1", true},
		{"", "dev", true},
		{"<v0.3.59", "v0.3.58", true},
		{"<v0.3.59", "0.3.58 (abc1234)", true},
		{"<v0.3.59", "v0.3.59", false},
		{"<=v0.3.59", "v0.3.59", true},
		{">=v0.3.50 <v0.3.59", "v0.3.49", false},
		{">=v0.3.50 <v0.3.59", "v0.3.50", true},
		{">v0.3.50", "v0.4.0", true},
		{"=v0.3.57", "v0.3.57-rc1", true},
		{"v0.3.57", "v0.3.58", false},
		{"<v0.3.59", "dev", false},
		{"<v0.3.59", "", false},
	} {
		n := Notice{ID: "x", Affects: tc.affects}
		if got := n.Applies(tc.version, now); got != tc.want {
			t.Errorf("Affects %q, version %q: got %v, want %v", tc.affects, tc.version, got, tc.want)
		}
	}
	expired := Notice{ID: "x", Expires: now}
	if expired.Applies("v1.0.0", now) {
		t.Error("a notice applies at its expiry")
	}
}

func TestFormat(t *testing.T) {
	n := Notice{ID: "x", Severity: Critical, Text: "restart your agent", URL: "https://shmem.example/r"}
	if got, want := n.Format(), "shmem notice (critical): restart your agent — https://shmem.example/r"; got != want {
		t.Errorf("Format = %q, want %q", got, want)
	}
	if got := (Notice{Severity: Info, Text: "hi"}).Format(); got != "shmem notice: hi" {
		t.Errorf("info Format = %q", got)
	}
}

func TestParseFile(t *testing.T) {
	for name, data := range map[string]string{
		"array":  `[{"id":"a","text":"t"}]`,
		"object": `{"notices":[{"id":"a","text":"t"}]}`,
	} {
		ns, err := ParseFile([]byte(data))
		if err != nil || len(ns) != 1 || ns[0].ID != "a" {
			t.Errorf("%s: got %+v, %v", name, ns, err)
		}
	}
	if _, err := ParseFile([]byte(`{"notices":`)); err == nil {
		t.Error("truncated JSON parsed")
	}
}
