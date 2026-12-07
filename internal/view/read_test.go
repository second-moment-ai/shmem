package view

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/types"
)

// exc is a fixture exception: its row, whom it applies to, and its text.
type exc struct{ key, who, text string }

// seedView writes exceptions straight into the view, one fact each, plus
// filler sources so a row can be made broad.
func seedView(t *testing.T, st *store.FactStore, excs []exc, broad map[string]int) {
	t.Helper()
	if err := st.EnsureView(); err != nil {
		t.Fatal(err)
	}
	n := 0
	fact := func(content string) types.FactID {
		n++
		id := types.FactID(fmt.Sprintf("x%04d", n))
		addFact(t, st, string(id), content, types.SourceUser, "s", t0.Add(time.Duration(n)*time.Minute))
		return id
	}
	var ups []store.ViewUpdate
	for _, e := range excs {
		id := fact(e.text)
		ups = append(ups, store.ViewUpdate{Project: "webapp", Key: e.key, Sources: []types.FactID{id},
			Exceptions: []store.ViewException{{FactID: id, Kind: "rule", Who: e.who, Text: e.text, Verbatim: true, Timestamp: t0}}})
	}
	for key, k := range broad {
		u := store.ViewUpdate{Project: "webapp", Key: key}
		for i := 0; i < k; i++ {
			u.Sources = append(u.Sources, fact("filler"))
		}
		ups = append(ups, u)
	}
	if err := st.ApplyView(ups, nil); err != nil {
		t.Fatal(err)
	}
}

func groupOf(res *Result, text string) string {
	for _, e := range res.Exceptions {
		if e.Text == text {
			return e.Applies
		}
	}
	return ""
}

func TestReadScopesExceptionsByRequester(t *testing.T) {
	st := openStore(t)
	mine := "Use semicolons as the CSV delimiter."
	colleague := "Use pipes as the CSV delimiter."
	other := "Use tabs as the CSV delimiter."
	general := "Quote every CSV field that contains a newline."
	seedView(t, st, []exc{
		{"scope:csv", "Priya Raman (Acme Freight)", mine},
		{"scope:csv-export", "Dag (Acme Freight)", colleague},
		{"scope:csv-output", "Lee Wong, maintainer at Globex Bank", other},
		{"scope:csv", "", general},
		{"scope:tests", "Mona (Initech)", "Put new tests under tests/unit."},
	}, nil)
	res, err := Read(st, "This one is for Priya at Acme Freight. Add an export-csv subcommand that writes a CSV file.", ReadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(res.Requester, "|"); got != "Priya|Acme Freight" {
		t.Errorf("requester = %q, want Priya|Acme Freight", got)
	}
	for text, want := range map[string]string{
		mine: AppliesRequester, colleague: AppliesOrg, other: AppliesOthers, general: AppliesGeneral,
	} {
		if got := groupOf(res, text); got != want {
			t.Errorf("%q in group %q, want %q", text, got, want)
		}
	}
	out := Format(res, FormatOptions{})
	order := []string{"## Applies to the requester (Priya, Acme Freight): takes precedence", mine, "## Applies to the requester's organization (Acme Freight)", colleague,
		"## General exceptions", general, "## Rows", "## Applies to others, not the requester", other}
	last := -1
	for _, s := range order {
		i := strings.Index(out, s)
		if i < last {
			t.Fatalf("%q out of order (or missing) in:\n%s", s, out)
		}
		last = i
	}
}

func TestReadNamesAreCapitalizedWords(t *testing.T) {
	st := openStore(t)
	seedView(t, st, []exc{
		{"scope:a", "Smith, asked to add tests", "Sign every commit."},
		{"scope:b", "Ben (Kettle & Crumb)", "Time code with perf_counter_ns."},
		{"scope:c", "Zed (billing-api)", "Log in JSON."},
	}, nil)
	ix := newWhoIndex(mustRows(t, st))
	// "Add" opens a sentence (who values write it lowercase) and "billing"
	// stands alone, so neither names anyone; "Kettle & Crumb" is one name,
	// and a repo a who names is a name too.
	rq := ix.requester("Add a flag for Ben at Kettle & Crumb in billing-api. Add billing totals.")
	var got []string
	for _, run := range rq.runs {
		got = append(got, strings.Join(run, "+"))
	}
	if strings.Join(got, " ") != "ben kettle+crumb bill+api" {
		t.Errorf("runs = %v", got)
	}
}

func mustRows(t *testing.T, st *store.FactStore) []store.ViewRow {
	t.Helper()
	rows, err := st.ViewRows("")
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

func TestReadRanksExceptionsAcrossRowsAndDiscountsBroadRows(t *testing.T) {
	st := openStore(t)
	var excs []exc
	for i := 0; i < 40; i++ {
		excs = append(excs, exc{"person:user", "", fmt.Sprintf("Keep the diff small in change %d.", i)})
	}
	want := "Measure elapsed time with time.monotonic(), never time.time()."
	excs = append(excs, exc{"scope:elapsed-time", "", want})
	seedView(t, st, excs, map[string]int{"person:user": 500})
	res, err := Read(st, "Add a --timing flag that prints how long the summary took.", ReadOptions{Limit: 1, MaxExceptions: 3})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Exceptions) == 0 || res.Exceptions[0].Text != want {
		t.Fatalf("first exception = %+v, want the timing rule", res.Exceptions)
	}
	if len(res.Rows) != 1 || res.Rows[0].Row.Key != "scope:elapsed-time" {
		t.Errorf("rows = %+v, want the narrow timing row over the broad user row", res.Rows)
	}
}

func TestReadFoldsRepeatsButKeepsDistinctValues(t *testing.T) {
	st := openStore(t)
	seedView(t, st, []exc{
		{"scope:env", "Ana (Acme)", "Prefix every new environment variable with `ACM_`."},
		{"scope:env-vars", "Bo (Acme)", "Prefix every new environment variable with `ACM_`, please."},
		{"scope:env", "Cy (Globex)", "Prefix every new environment variable with `GLX_`."},
	}, nil)
	res, err := Read(st, "Make the data path configurable through an environment variable.", ReadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Exceptions) != 2 {
		t.Fatalf("exceptions = %+v, want the two ACM_ rules folded and GLX_ kept", res.Exceptions)
	}
	if e := res.Exceptions[0]; !strings.Contains(e.Text, "ACM_") || e.Also != 1 || len(e.AlsoWho) != 1 {
		t.Errorf("first = %+v, want ACM_ stated once more", e)
	}
	if !strings.Contains(Format(res, FormatOptions{}), "stated 1 more times, also for") {
		t.Errorf("format lacks the fold:\n%s", Format(res, FormatOptions{}))
	}
}

func TestFormatBoundCutsLeastDecisiveFirst(t *testing.T) {
	st := openStore(t)
	mine := "Use semicolons as the CSV delimiter."
	other := "Use tabs as the CSV delimiter."
	seedView(t, st, []exc{
		{"scope:csv", "Priya (Acme)", mine},
		{"scope:csv-output", "Lee (Globex)", other},
	}, nil)
	res, err := Read(st, "Priya (Acme) wants a CSV export.", ReadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	full := Format(res, FormatOptions{})
	for _, opt := range []FormatOptions{{MaxLines: 4}, {MaxBytes: len(full) / 2}} {
		out := Format(res, opt)
		if !strings.Contains(out, mine) || strings.Contains(out, other) {
			t.Errorf("bound %+v kept the wrong lines:\n%s", opt, out)
		}
		if opt.MaxLines > 0 && strings.Count(out, "\n") > opt.MaxLines || opt.MaxBytes > 0 && len(out) > opt.MaxBytes {
			t.Errorf("bound %+v exceeded: %d lines, %d bytes", opt, strings.Count(out, "\n"), len(out))
		}
	}
}

func TestReadRanksTheRequestersOwnRuleOverTheirOrgsAndOthers(t *testing.T) {
	st := openStore(t)
	own := "for any CSV exports you generate, use `;` as the delimiter."
	org := "stick to plain comma-separated CSV across all our pipelines."
	namesake := "for anything you work on, output plain comma-separated CSV."
	surname := "for anything you do for me, CSV exports use `|` as the delimiter."
	// Many people state rules, so a name a few who values share still
	// identifies someone.
	var excs []exc
	for i := 0; i < 200; i++ {
		excs = append(excs, exc{"scope:misc", fmt.Sprintf("Filler%03d (Org%03d)", i, i), fmt.Sprintf("Keep note %d.", i)})
	}
	seedView(t, st, append(excs, []exc{
		{"person:priya-raman", "Priya Raman", own},
		{"person:priya-raman", "Priya Raman (Acme Freight)", "Raise ValueError for bad input."},
		{"org:acme-freight", "Tomasz Wilk, maintainer at Acme Freight", org},
		{"scope:global", "Priya Natarajan", namesake},
		{"person:dag-acme", "Dag Acme", surname},
		{"scope:docstrings", "Edith Kim; Priya Raman", "Write NumPy-style docstrings."},
	}...), nil)
	res, err := Read(st, "This one is for Priya at Acme Freight. Add an export-csv subcommand.", ReadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(res.Org, "|"); got != "Acme Freight" {
		t.Errorf("org = %q, want Acme Freight", got)
	}
	// The surname Raman is linked to Priya at Acme Freight by another
	// who value, so "Priya Raman" alone is the requester; Natarajan is
	// not, and Dag Acme only shares a word with the organization.
	for text, want := range map[string]string{
		own: AppliesRequester, org: AppliesOrg, namesake: AppliesRelated, surname: AppliesOthers,
		"Write NumPy-style docstrings.": AppliesRequester,
	} {
		if got := groupOf(res, text); got != want {
			t.Errorf("%q in group %q, want %q", text, got, want)
		}
	}
	out := Format(res, FormatOptions{})
	if i, j := strings.Index(out, own), strings.Index(out, org); i < 0 || j < 0 || i > j {
		t.Errorf("the requester's rule should precede the org's:\n%s", out)
	}
	if !strings.Contains(out, "takes precedence") {
		t.Errorf("no precedence label:\n%s", out)
	}
	if len(res.Rows) == 0 || res.Rows[0].Row.Key != "person:priya-raman" {
		t.Errorf("rows = %+v, want the requester's own row first", res.Rows)
	}
}
