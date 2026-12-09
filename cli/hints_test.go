package cli

import (
	"bytes"
	"strings"
	"testing"
)

// TestPostImportOrientation_MultiProjectImportFromEmptyCwd covers finding #4:
// when the user just imported into named projects but their cwd resolves to
// an empty `default` project, the orientation should LEAD with the imported
// projects (not gaslight the user about their empty cwd).
func TestPostImportOrientation_MultiProjectImportFromEmptyCwd(t *testing.T) {
	counts := map[string]int{
		"default":             0,
		"dmm-elm":             42,
		"dmm":                 249,
		"diving-meet-manager": 414,
	}
	imported := map[string]int{
		"dmm-elm":             42,
		"dmm":                 249,
		"diving-meet-manager": 414,
	}

	var buf bytes.Buffer
	printPostImportOrientation(&buf, counts, imported, "default")
	out := buf.String()

	// Must surface each imported project by name.
	for _, want := range []string{"dmm-elm", "dmm", "diving-meet-manager"} {
		if !strings.Contains(out, want) {
			t.Errorf("orientation missing imported project %q\nOUTPUT:\n%s", want, out)
		}
	}

	// Must show "Imported into projects:" heading rather than the misleading
	// "Current directory resolves to project: default (0 facts)" lead.
	if !strings.Contains(out, "Imported into projects:") {
		t.Errorf("expected 'Imported into projects:' heading\nOUTPUT:\n%s", out)
	}

	// Largest imported project should be the suggested ask target.
	// Use SHMEM_DEFAULT_PROJECT (not the deprecated SHMEM_PROJECT) so the
	// suggestion doesn't immediately trip the deprecation warning.
	if !strings.Contains(out, "SHMEM_DEFAULT_PROJECT=diving-meet-manager shmem ask") {
		t.Errorf("expected suggested ask command for largest imported project\nOUTPUT:\n%s", out)
	}
	if strings.Contains(out, "SHMEM_PROJECT=") {
		t.Errorf("hint suggests deprecated SHMEM_PROJECT var\nOUTPUT:\n%s", out)
	}

	// The misleading "Current directory resolves to project: default (0 facts)"
	// lead must NOT appear before the imported-projects block in the new mode.
	// (We do mention it as a parenthetical follow-up, but never as the lead.)
	lead := strings.SplitN(strings.TrimSpace(out), "\n", 2)[0]
	if strings.Contains(lead, "Current directory resolves") {
		t.Errorf("lead line still gaslights about empty cwd: %q\nOUTPUT:\n%s", lead, out)
	}
}

// TestPostImportOrientation_SingleProjectMatchesCwd covers the friendly case
// where the user's cwd already resolves to the project they imported into.
// In that case the existing "Current directory resolves to ..." line is fine.
func TestPostImportOrientation_SingleProjectMatchesCwd(t *testing.T) {
	counts := map[string]int{"shmem": 88}
	imported := map[string]int{"shmem": 88}

	var buf bytes.Buffer
	printPostImportOrientation(&buf, counts, imported, "shmem")
	out := buf.String()

	if !strings.Contains(out, "Current directory resolves to project: shmem (88 facts)") {
		t.Errorf("expected cwd resolution line for matching cwd case\nOUTPUT:\n%s", out)
	}
	// No "Imported into projects:" heading needed when cwd matches.
	if strings.Contains(out, "Imported into projects:") {
		t.Errorf("did not expect multi-project heading for single-project match\nOUTPUT:\n%s", out)
	}
}

// TestPostImportOrientation_NothingImported is the no-op case (e.g. a re-run
// where every fact was a duplicate). Should print the cwd line and, if the
// cwd is empty, the legacy "other projects with memories" hint.
func TestPostImportOrientation_NothingImported(t *testing.T) {
	counts := map[string]int{"other-project": 50}
	imported := map[string]int{}

	var buf bytes.Buffer
	printPostImportOrientation(&buf, counts, imported, "default")
	out := buf.String()

	if !strings.Contains(out, "Current directory resolves to project: default (0 facts)") {
		t.Errorf("expected cwd resolution line\nOUTPUT:\n%s", out)
	}
	if !strings.Contains(out, "Other projects with memories:") {
		t.Errorf("expected legacy 'other projects' hint when cwd empty\nOUTPUT:\n%s", out)
	}
	if !strings.Contains(out, "SHMEM_DEFAULT_PROJECT=other-project") {
		t.Errorf("expected suggestion for non-empty other project\nOUTPUT:\n%s", out)
	}
}

// TestPrintOtherProjectsHint_SourcesFromUnifiedDBMap covers finding #1: the
// hint candidate set comes from the caller-provided unified-DB counts map,
// not from the legacy projects.ListProjects() registry. A project tag that
// exists only as a row in the unified DB (no legacy dir) must surface.
func TestPrintOtherProjectsHint_SourcesFromUnifiedDBMap(t *testing.T) {
	// Simulates the post-import state: projects tagged in the unified DB
	// only — projects.ListProjects() (which the OLD impl walked) would
	// return nothing because no per-project legacy dir exists.
	counts := map[string]int{
		"dmm":                 249,
		"diving-meet-manager": 414,
		"default":             0,
	}

	var buf bytes.Buffer
	printOtherProjectsHint(&buf, counts, "default", 3)
	out := buf.String()

	if !strings.Contains(out, "SHMEM_DEFAULT_PROJECT=dmm ") || !strings.Contains(out, "SHMEM_DEFAULT_PROJECT=diving-meet-manager") {
		t.Errorf("expected both unified-DB tags to surface\nOUTPUT:\n%s", out)
	}
	// The 414-count project should appear before the 249-count one
	// (descending order by fact count).
	if strings.Index(out, "414 facts") > strings.Index(out, "249 facts") {
		t.Errorf("expected descending fact-count ordering\nOUTPUT:\n%s", out)
	}
}

// TestPrintOtherProjectsHint_QuietWhenNoCandidates makes sure we don't print
// a useless empty header when there's nothing to suggest.
func TestPrintOtherProjectsHint_QuietWhenNoCandidates(t *testing.T) {
	counts := map[string]int{"default": 0}

	var buf bytes.Buffer
	printOtherProjectsHint(&buf, counts, "default", 3)
	if buf.Len() != 0 {
		t.Errorf("expected no output when no other projects have facts, got:\n%s", buf.String())
	}
}

// The store reports facts in no project under "". The post-import hint
// names them "default", as every listing does, and never suggests a
// blank project name.
func TestPrintPostImportOrientation_NoProjectFactsAreDefault(t *testing.T) {
	counts := map[string]int{"": 7, "alpha": 0}
	var buf bytes.Buffer
	printPostImportOrientation(&buf, counts, nil, "alpha")
	out := buf.String()
	if strings.Contains(out, "SHMEM_DEFAULT_PROJECT= ") {
		t.Errorf("hint suggests a blank project name\nOUTPUT:\n%s", out)
	}
	if !strings.Contains(out, "SHMEM_DEFAULT_PROJECT=default shmem ask") || !strings.Contains(out, "(7 facts)") {
		t.Errorf("expected facts in no project suggested as default (7 facts)\nOUTPUT:\n%s", out)
	}

	// From the default project itself, its own count is the folded one.
	buf.Reset()
	printPostImportOrientation(&buf, counts, nil, "default")
	if !strings.Contains(buf.String(), "resolves to project: default (7 facts)") {
		t.Errorf("expected default's own count to include facts in no project\nOUTPUT:\n%s", buf.String())
	}
}

// A space shared in from another account ("owner/name") is readable but
// not a project the user can switch to, so the hint never suggests it,
// however many facts it holds.
func TestPrintOtherProjectsHint_SkipsSharedSpaces(t *testing.T) {
	counts := map[string]int{
		"alpha":                120,
		"bob@example.com/team": 300,
	}

	var buf bytes.Buffer
	printOtherProjectsHint(&buf, counts, "default", 3)
	out := buf.String()

	if strings.Contains(out, "bob@example.com/team") {
		t.Errorf("shared space suggested as a project\nOUTPUT:\n%s", out)
	}
	if !strings.Contains(out, "SHMEM_DEFAULT_PROJECT=alpha ") {
		t.Errorf("expected alpha suggested\nOUTPUT:\n%s", out)
	}
}
