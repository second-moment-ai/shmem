package cli

import (
	"strings"
	"testing"

	"github.com/second-moment-ai/shmem/internal/projects"
)

func TestResolveTargetsValidatesExplicitTo(t *testing.T) {
	root := t.TempDir()
	t.Setenv("SHMEM_ROOT", root)

	// No --to: the default target needs no validation (auto-created on
	// first share).
	f := &shareFlags{}
	targets, err := f.resolveTargets("")
	if err != nil || len(targets) != 1 {
		t.Fatalf("default target: %v %v", targets, err)
	}

	// An explicit --to naming a missing project is more likely a typo
	// than an intent to create.
	f = &shareFlags{to: []string{"team-memoriez"}}
	if _, err := f.resolveTargets(""); err == nil || !strings.Contains(err.Error(), "--create") {
		t.Fatalf("missing explicit target should error with the --create hint, got %v", err)
	}

	// --create overrides; an existing project passes.
	f = &shareFlags{to: []string{"team-memoriez"}, create: true}
	if _, err := f.resolveTargets(""); err != nil {
		t.Fatalf("--create should bypass validation: %v", err)
	}
	if _, err := projects.CreateProject("real-space", ""); err != nil {
		t.Fatal(err)
	}
	f = &shareFlags{to: []string{"real-space"}}
	if _, err := f.resolveTargets(""); err != nil {
		t.Fatalf("existing target should pass: %v", err)
	}

	// Foreign refs are validated server-side, not here.
	f = &shareFlags{to: []string{"alice/her-space"}}
	if _, err := f.resolveTargets(""); err != nil {
		t.Fatalf("foreign refs skip local validation: %v", err)
	}

	// A nomination's pre-aimed target wins over the default.
	f = &shareFlags{}
	targets, err = f.resolveTargets("perf-notes")
	if err != nil || len(targets) != 1 || targets[0] != "perf-notes" {
		t.Fatalf("pre-aimed target: %v %v", targets, err)
	}
}
