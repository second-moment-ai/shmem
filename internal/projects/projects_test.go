package projects

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestValidateProjectName(t *testing.T) {
	tests := []struct {
		name    string
		wantErr bool
	}{
		{"default", false},
		{"a", false},
		{"my-project", false},
		{"work-frontend", false},
		{"abc123", false},
		{"a1", false},
		{"123", false},

		// Invalid names
		{"", true},           // empty
		{"-abc", true},       // starts with hyphen
		{"abc-", true},       // ends with hyphen
		{"ABC", true},        // uppercase
		{"my project", true}, // space
		{"my_project", true}, // underscore
		{strings.Repeat("a", MaxNameLength+1), true}, // too long
		{strings.Repeat("a", MaxNameLength), false},  // max length ok
	}

	for _, tt := range tests {
		err := ValidateProjectName(tt.name)
		if (err != nil) != tt.wantErr {
			t.Errorf("ValidateProjectName(%q) error=%v, wantErr=%v", tt.name, err, tt.wantErr)
		}
	}
}

func TestGetShmemRoot(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("SHMEM_ROOT", tmp)

	root := GetShmemRoot()
	if root != tmp {
		t.Errorf("GetShmemRoot() = %q, want %q", root, tmp)
	}
}

func TestGetShmemRootDefault(t *testing.T) {
	t.Setenv("SHMEM_ROOT", "")
	root := GetShmemRoot()
	home, _ := os.UserHomeDir()
	want := filepath.Join(home, ".shmem")
	if root != want {
		t.Errorf("GetShmemRoot() = %q, want %q", root, want)
	}
}

// The note in a new project's db.json says where its facts are stored:
// in the root the project was created in, not always ~/.shmem.
func TestCreateProjectNoteNamesActiveRoot(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	sep := string(filepath.Separator)
	note := func(t *testing.T) string {
		t.Helper()
		path, err := CreateProject("noted", "")
		if err != nil {
			t.Fatalf("CreateProject: %v", err)
		}
		data, err := os.ReadFile(filepath.Join(path, "db.json"))
		if err != nil {
			t.Fatal(err)
		}
		var marker struct {
			Note string `json:"note"`
		}
		if err := json.Unmarshal(data, &marker); err != nil {
			t.Fatalf("db.json: %v\n%s", err, data)
		}
		return marker.Note
	}

	t.Setenv("SHMEM_ROOT", "")
	if got, want := note(t), "Fact storage lives at "+filepath.Join("~", ".shmem", "db")+sep+"."; !strings.Contains(got, want) {
		t.Errorf("default root: note = %q, want it to say %q", got, want)
	}

	root := filepath.Join(t.TempDir(), "sandbox")
	t.Setenv("SHMEM_ROOT", root)
	if got, want := note(t), "Fact storage lives at "+filepath.Join(root, "db")+sep+"."; !strings.Contains(got, want) {
		t.Errorf("another root: note = %q, want it to say %q", got, want)
	}
}

func TestCreateAndListProjects(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("SHMEM_ROOT", tmp)

	// Create a project
	path, err := CreateProject("test-project", "A test project")
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	if path == "" {
		t.Fatal("CreateProject returned empty path")
	}

	// Verify directory exists
	if _, err := os.Stat(path); os.IsNotExist(err) {
		t.Fatalf("project dir not created: %s", path)
	}

	// Verify db.json exists
	if _, err := os.Stat(filepath.Join(path, "db.json")); os.IsNotExist(err) {
		t.Fatal("db.json not created")
	}

	// List projects
	projects, err := ListProjects()
	if err != nil {
		t.Fatalf("ListProjects: %v", err)
	}
	if len(projects) != 1 {
		t.Fatalf("ListProjects returned %d projects, want 1", len(projects))
	}
	if projects[0].Name != "test-project" {
		t.Errorf("project name = %q, want %q", projects[0].Name, "test-project")
	}
	if projects[0].Description != "A test project" {
		t.Errorf("project description = %q, want %q", projects[0].Description, "A test project")
	}
}

func TestCreateDuplicateProject(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("SHMEM_ROOT", tmp)

	_, err := CreateProject("dupe", "first")
	if err != nil {
		t.Fatalf("first CreateProject: %v", err)
	}

	_, err = CreateProject("dupe", "second")
	if err == nil {
		t.Fatal("expected error for duplicate project")
	}
}

func TestDeleteProject(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("SHMEM_ROOT", tmp)

	_, err := CreateProject("to-delete", "")
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	if !ProjectExists("to-delete") {
		t.Fatal("project should exist before deletion")
	}

	err = DeleteProject("to-delete")
	if err != nil {
		t.Fatalf("DeleteProject: %v", err)
	}

	if ProjectExists("to-delete") {
		t.Fatal("project should not exist after deletion")
	}
}

func TestDeleteDefaultProject(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("SHMEM_ROOT", tmp)

	err := DeleteProject("default")
	if err != ErrDeleteDefault {
		t.Errorf("DeleteProject('default') = %v, want ErrDeleteDefault", err)
	}
}

func TestDeleteNonexistentProject(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("SHMEM_ROOT", tmp)

	err := DeleteProject("nonexistent")
	if err == nil {
		t.Fatal("expected error for nonexistent project")
	}
}

func TestEnsureDefaultProject(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("SHMEM_ROOT", tmp)

	path, err := EnsureDefaultProject()
	if err != nil {
		t.Fatalf("EnsureDefaultProject: %v", err)
	}

	// Should be under projects/default
	expected := filepath.Join(tmp, "projects", "default")
	if path != expected {
		t.Errorf("path = %q, want %q", path, expected)
	}

	// Call again — should be idempotent
	path2, err := EnsureDefaultProject()
	if err != nil {
		t.Fatalf("second EnsureDefaultProject: %v", err)
	}
	if path2 != path {
		t.Errorf("second call returned %q, want %q", path2, path)
	}
}

func TestGetCurrentProject(t *testing.T) {
	// Chdir to a temp dir with no .shmem/project anywhere on the walkup,
	// otherwise this test picks up the project file in the repo root.
	t.Chdir(t.TempDir())
	SuppressShmemProjectWarning = true
	defer func() { SuppressShmemProjectWarning = false }()

	t.Setenv("SHMEM_PROJECT", "")
	t.Setenv("SHMEM_DEFAULT_PROJECT", "")
	if got := GetCurrentProject(); got != "default" {
		t.Errorf("GetCurrentProject() = %q, want %q", got, "default")
	}

	// SHMEM_DEFAULT_PROJECT is the new "global mode" key.
	t.Setenv("SHMEM_DEFAULT_PROJECT", "custom")
	if got := GetCurrentProject(); got != "custom" {
		t.Errorf("GetCurrentProject() with SHMEM_DEFAULT_PROJECT = %q, want %q", got, "custom")
	}

	// Deprecated SHMEM_PROJECT still works for backcompat — but
	// SHMEM_DEFAULT_PROJECT wins when both are set.
	t.Setenv("SHMEM_PROJECT", "deprecated-name")
	if got := GetCurrentProject(); got != "custom" {
		t.Errorf("SHMEM_DEFAULT_PROJECT must beat SHMEM_PROJECT: got %q, want custom", got)
	}

	// When only SHMEM_PROJECT is set, it's still honored (deprecation
	// warning suppressed in this test).
	t.Setenv("SHMEM_DEFAULT_PROJECT", "")
	if got := GetCurrentProject(); got != "deprecated-name" {
		t.Errorf("SHMEM_PROJECT fallback: got %q, want deprecated-name", got)
	}
}

func TestGetCurrentProjectFromShmemFile(t *testing.T) {
	// .shmem/project marker is the canonical mechanism — wins over both
	// SHMEM_DEFAULT_PROJECT and the deprecated SHMEM_PROJECT, because
	// per-directory routing is more specific than global config.
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, ".shmem"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".shmem", "project"), []byte("my-proj\n"), 0644); err != nil {
		t.Fatal(err)
	}

	t.Chdir(root)
	SuppressShmemProjectWarning = true
	defer func() { SuppressShmemProjectWarning = false }()
	t.Setenv("SHMEM_PROJECT", "")
	t.Setenv("SHMEM_DEFAULT_PROJECT", "")

	if got := GetCurrentProject(); got != "my-proj" {
		t.Errorf("GetCurrentProject() = %q, want %q", got, "my-proj")
	}

	// Marker file beats both env vars.
	t.Setenv("SHMEM_DEFAULT_PROJECT", "env-default")
	t.Setenv("SHMEM_PROJECT", "env-deprecated")
	if got := GetCurrentProject(); got != "my-proj" {
		t.Errorf("marker should win over env: got %q, want my-proj", got)
	}
}

func TestSuppressShmemProjectWarning(t *testing.T) {
	// shmem-mcp sets SuppressShmemProjectWarning=true at startup so its
	// SHMEM_PROJECT consumption doesn't print the CLI deprecation notice.
	// Hard to assert the absence of stderr output portably, but we can at
	// least exercise the flag path and confirm resolution still works.
	t.Chdir(t.TempDir())
	t.Setenv("SHMEM_PROJECT", "mcp-instance")
	t.Setenv("SHMEM_DEFAULT_PROJECT", "")

	SuppressShmemProjectWarning = true
	defer func() { SuppressShmemProjectWarning = false }()

	if got := GetCurrentProject(); got != "mcp-instance" {
		t.Errorf("got %q, want mcp-instance", got)
	}
}

func TestGetCurrentProjectWalksUp(t *testing.T) {
	// .shmem/project in an ancestor should resolve from a deep subdirectory.
	root := t.TempDir()
	sub := filepath.Join(root, "a", "b", "c")
	if err := os.MkdirAll(sub, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, ".shmem"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".shmem", "project"), []byte("ancestor-proj"), 0644); err != nil {
		t.Fatal(err)
	}

	t.Chdir(sub)
	t.Setenv("SHMEM_PROJECT", "")

	if got := GetCurrentProject(); got != "ancestor-proj" {
		t.Errorf("GetCurrentProject() = %q, want %q", got, "ancestor-proj")
	}
}

func TestFindProjectFromDirEmptyFile(t *testing.T) {
	// An empty .shmem/project file should not match; walkup continues.
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, ".shmem"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".shmem", "project"), []byte("   \n"), 0644); err != nil {
		t.Fatal(err)
	}

	if name, ok := findProjectFromDir(root); ok {
		t.Errorf("findProjectFromDir with whitespace-only file = (%q, true), want (\"\", false)", name)
	}
}

func TestGetCurrentProjectPath(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("SHMEM_ROOT", tmp)
	t.Setenv("SHMEM_PROJECT", "")
	// Ensure no .shmem/project is picked up from the walkup.
	t.Chdir(t.TempDir())

	// Default project — should create it
	path, err := GetCurrentProjectPath()
	if err != nil {
		t.Fatalf("GetCurrentProjectPath: %v", err)
	}
	expected := filepath.Join(tmp, "projects", "default")
	if path != expected {
		t.Errorf("path = %q, want %q", path, expected)
	}
}

func TestGetCurrentProjectPathNonexistent(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("SHMEM_ROOT", tmp)
	t.Setenv("SHMEM_PROJECT", "nonexistent")

	_, err := GetCurrentProjectPath()
	if err == nil {
		t.Fatal("expected error for nonexistent project")
	}
}

func TestProjectExists(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("SHMEM_ROOT", tmp)

	if ProjectExists("nope") {
		t.Fatal("project should not exist")
	}

	_, _ = CreateProject("exists", "")
	if !ProjectExists("exists") {
		t.Fatal("project should exist")
	}
}

func TestGetProjectInfo(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("SHMEM_ROOT", tmp)

	_, _ = CreateProject("info-test", "Test description")

	info, err := GetProjectInfo("info-test")
	if err != nil {
		t.Fatalf("GetProjectInfo: %v", err)
	}
	if info.Name != "info-test" {
		t.Errorf("name = %q, want %q", info.Name, "info-test")
	}
	if info.Description != "Test description" {
		t.Errorf("description = %q, want %q", info.Description, "Test description")
	}
}

func TestGetProjectInfoNotFound(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("SHMEM_ROOT", tmp)

	_, err := GetProjectInfo("missing")
	if err == nil {
		t.Fatal("expected error for missing project")
	}
}

func TestListProjectsEmpty(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("SHMEM_ROOT", tmp)

	projects, err := ListProjects()
	if err != nil {
		t.Fatalf("ListProjects: %v", err)
	}
	if len(projects) != 0 {
		t.Errorf("expected 0 projects, got %d", len(projects))
	}
}

func TestSetProjectPrivate(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("SHMEM_ROOT", tmp)

	// SetProjectPrivate on a nonexistent project returns ErrNotFound.
	if err := SetProjectPrivate("ghost", true); err == nil {
		t.Fatal("expected ErrNotFound for unknown project, got nil")
	}

	// Create two projects.
	if _, err := CreateProject("alpha", "first"); err != nil {
		t.Fatalf("CreateProject alpha: %v", err)
	}
	if _, err := CreateProject("beta", "second"); err != nil {
		t.Fatalf("CreateProject beta: %v", err)
	}

	// Neither is private initially.
	if IsProjectPrivate("alpha") {
		t.Error("alpha should not be private initially")
	}
	if IsProjectPrivate("beta") {
		t.Error("beta should not be private initially")
	}
	if got := PrivateProjectNames(); len(got) != 0 {
		t.Errorf("PrivateProjectNames() = %v, want empty", got)
	}

	// Mark alpha private.
	if err := SetProjectPrivate("alpha", true); err != nil {
		t.Fatalf("SetProjectPrivate alpha true: %v", err)
	}
	if !IsProjectPrivate("alpha") {
		t.Error("alpha should be private after SetProjectPrivate(true)")
	}
	if IsProjectPrivate("beta") {
		t.Error("beta should still not be private")
	}
	privates := PrivateProjectNames()
	if len(privates) != 1 || privates[0] != "alpha" {
		t.Errorf("PrivateProjectNames() = %v, want [alpha]", privates)
	}

	// ProjectInfo via ListProjects reflects the flag.
	list, err := ListProjects()
	if err != nil {
		t.Fatalf("ListProjects: %v", err)
	}
	for _, p := range list {
		switch p.Name {
		case "alpha":
			if !p.Private {
				t.Error("ListProjects: alpha.Private should be true")
			}
		case "beta":
			if p.Private {
				t.Error("ListProjects: beta.Private should be false")
			}
		}
	}

	// Clear private flag.
	if err := SetProjectPrivate("alpha", false); err != nil {
		t.Fatalf("SetProjectPrivate alpha false: %v", err)
	}
	if IsProjectPrivate("alpha") {
		t.Error("alpha should no longer be private after SetProjectPrivate(false)")
	}
	if got := PrivateProjectNames(); len(got) != 0 {
		t.Errorf("PrivateProjectNames() after clear = %v, want empty", got)
	}
}
