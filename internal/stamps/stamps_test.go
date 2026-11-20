package stamps

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/types"
)

func TestNormalizeRemote(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	cases := []struct{ in, want string }{
		{"git@github.com:acme/billing.git", "github.com/acme/billing"},
		{"git@github.com:acme/billing", "github.com/acme/billing"},
		{"github.com:acme/billing.git", "github.com/acme/billing"},
		{"https://github.com/acme/billing.git", "github.com/acme/billing"},
		{"https://github.com/acme/billing", "github.com/acme/billing"},
		{"https://github.com/acme/billing/", "github.com/acme/billing"},
		{"https://GitHub.com/acme/billing.git", "github.com/acme/billing"},
		{"http://github.com/acme/billing", "github.com/acme/billing"},
		{"https://alice@github.com/acme/billing.git", "github.com/acme/billing"},
		{"https://alice:s3cr3t@github.com/acme/billing.git", "github.com/acme/billing"},
		{"https://x-access-token:ghp_abc@github.com/acme/billing.git", "github.com/acme/billing"},
		{"https://alice:p@ss@github.com/acme/billing.git", "github.com/acme/billing"},
		{"https://github.com/acme/billing.git?token=abc#frag", "github.com/acme/billing"},
		{"ssh://git@github.com/acme/billing.git", "github.com/acme/billing"},
		{"ssh://git@github.com:22/acme/billing.git", "github.com/acme/billing"},
		{"git+ssh://git@github.com/acme/billing.git", "github.com/acme/billing"},
		{"git://example.org/tools/widget.git", "example.org/tools/widget"},
		{"https://gitlab.example.com:8443/group/sub/proj.git", "gitlab.example.com/group/sub/proj"},
		{"file://" + filepath.ToSlash(filepath.Join(home, "repos", "x.git")), "~/repos/x"},
		{filepath.Join(home, "repos", "x.git"), "~/repos/x"},
		{"/srv/git/x.git", filepath.Clean("/srv/git/x")},
		{"", ""},
	}
	for _, c := range cases {
		if got := NormalizeRemote(c.in); got != c.want {
			t.Errorf("NormalizeRemote(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestHomeRelative(t *testing.T) {
	home := filepath.Join(string(filepath.Separator), "home", "user")
	cases := []struct{ in, want string }{
		{home, "~"},
		{home + string(filepath.Separator), "~"},
		{filepath.Join(home, "src", "billing"), "~/src/billing"},
		{filepath.Join(home, "src", "..", "notes"), "~/notes"},
		{filepath.Join(string(filepath.Separator), "home", "username"), filepath.Join(string(filepath.Separator), "home", "username")},
		{filepath.Join(string(filepath.Separator), "srv", "app"), filepath.Join(string(filepath.Separator), "srv", "app")},
		{"", ""},
	}
	for _, c := range cases {
		if got := homeRelative(c.in, home); got != c.want {
			t.Errorf("homeRelative(%q) = %q, want %q", c.in, got, c.want)
		}
	}
	if got := homeRelative(filepath.Join(home, "x"), ""); got != filepath.Join(home, "x") {
		t.Errorf("unknown home: got %q", got)
	}
}

func TestCloud(t *testing.T) {
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	cases := []struct {
		env  map[string]string
		want string
	}{
		{map[string]string{}, ""},
		{map[string]string{"CLAUDE_CODE_REMOTE": "true"}, "claude-code-cloud"},
		{map[string]string{"CLAUDE_CODE_REMOTE": "false"}, ""},
		{map[string]string{"CODESPACES": "true"}, "codespaces"},
		{map[string]string{"GITHUB_ACTIONS": "true"}, "github-actions"},
		{map[string]string{"GITHUB_ACTIONS": "true", "CLAUDE_CODE_REMOTE": "true"}, "claude-code-cloud"},
	}
	for _, c := range cases {
		if got := Cloud(env(c.env)); got != c.want {
			t.Errorf("Cloud(%v) = %q, want %q", c.env, got, c.want)
		}
	}
}

// writeFile creates path's parent directories and writes content.
func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// fakeRepo lays out the .git files Git reads: HEAD and config.
func fakeRepo(t *testing.T, dir, head, config string) {
	t.Helper()
	writeFile(t, filepath.Join(dir, ".git", "HEAD"), head)
	writeFile(t, filepath.Join(dir, ".git", "config"), config)
}

const originConfig = `[core]
	bare = false
[remote "upstream"]
	url = https://github.com/upstream/billing.git
[remote "origin"]
	url = git@github.com:acme/billing.git
	fetch = +refs/heads/*:refs/remotes/origin/*
[branch "main"]
	remote = origin
`

func TestGit(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	t.Run("origin and branch from a subdirectory", func(t *testing.T) {
		repo := filepath.Join(home, "src", "billing")
		fakeRepo(t, repo, "ref: refs/heads/feature/x\n", originConfig)
		sub := filepath.Join(repo, "internal", "pkg")
		if err := os.MkdirAll(sub, 0o755); err != nil {
			t.Fatal(err)
		}
		r, b := Git(sub)
		if r != "github.com/acme/billing" || b != "feature/x" {
			t.Fatalf("Git = (%q, %q)", r, b)
		}
	})

	t.Run("detached head has no branch", func(t *testing.T) {
		repo := filepath.Join(home, "src", "detached")
		fakeRepo(t, repo, "0123456789abcdef0123456789abcdef01234567\n", originConfig)
		r, b := Git(repo)
		if r != "github.com/acme/billing" || b != "" {
			t.Fatalf("Git = (%q, %q)", r, b)
		}
	})

	t.Run("reftable stub HEAD is no branch", func(t *testing.T) {
		repo := filepath.Join(home, "src", "reftable")
		fakeRepo(t, repo, "ref: refs/heads/.invalid\n", originConfig)
		if r, b := Git(repo); r != "github.com/acme/billing" || b != "" {
			t.Fatalf("Git = (%q, %q)", r, b)
		}
	})

	t.Run("first remote when there is no origin", func(t *testing.T) {
		repo := filepath.Join(home, "src", "fork")
		fakeRepo(t, repo, "ref: refs/heads/main\n", "[remote \"mine\"]\n\turl = https://bob:tok@example.com/bob/fork.git\n")
		if r, _ := Git(repo); r != "example.com/bob/fork" {
			t.Fatalf("repo = %q", r)
		}
	})

	t.Run("no remote is the home-relative root", func(t *testing.T) {
		repo := filepath.Join(home, "notes")
		fakeRepo(t, repo, "ref: refs/heads/main\n", "[core]\n\tbare = false\n")
		r, b := Git(filepath.Join(repo))
		if r != "~/notes" || b != "main" {
			t.Fatalf("Git = (%q, %q)", r, b)
		}
	})

	t.Run("worktree folds into the main repo", func(t *testing.T) {
		main := filepath.Join(home, "src", "app")
		fakeRepo(t, main, "ref: refs/heads/main\n", "[core]\n\tbare = false\n")
		wtGit := filepath.Join(main, ".git", "worktrees", "topic")
		writeFile(t, filepath.Join(wtGit, "HEAD"), "ref: refs/heads/topic\n")
		writeFile(t, filepath.Join(wtGit, "commondir"), "../..\n")
		wt := filepath.Join(home, "worktrees", "topic")
		writeFile(t, filepath.Join(wt, ".git"), "gitdir: "+wtGit+"\n")

		r, b := Git(wt)
		if r != "~/src/app" || b != "topic" {
			t.Fatalf("no-remote worktree: Git = (%q, %q)", r, b)
		}

		// With a remote, the worktree reports the main repo's origin.
		main2 := filepath.Join(home, "src", "app2")
		fakeRepo(t, main2, "ref: refs/heads/main\n", originConfig)
		wtGit2 := filepath.Join(main2, ".git", "worktrees", "topic")
		writeFile(t, filepath.Join(wtGit2, "HEAD"), "ref: refs/heads/topic\n")
		writeFile(t, filepath.Join(wtGit2, "commondir"), "../..\n")
		wt2 := filepath.Join(home, "worktrees", "topic2")
		writeFile(t, filepath.Join(wt2, ".git"), "gitdir: "+wtGit2+"\n")
		if r, b := Git(wt2); r != "github.com/acme/billing" || b != "topic" {
			t.Fatalf("worktree with origin: Git = (%q, %q)", r, b)
		}
	})

	t.Run("outside a repository", func(t *testing.T) {
		if r, b := Git(t.TempDir()); r != "" || b != "" {
			t.Fatalf("Git = (%q, %q), want empty", r, b)
		}
	})
}

func TestCapture(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("CLAUDE_CODE_REMOTE", "true")
	repo := filepath.Join(home, "src", "billing")
	fakeRepo(t, repo, "ref: refs/heads/main\n", originConfig)

	got := Capture(repo, projects.SourceMarker)
	want := map[string]string{
		types.StampRepo:          "github.com/acme/billing",
		types.StampBranch:        "main",
		types.StampDir:           "~/src/billing",
		types.StampCloud:         "claude-code-cloud",
		types.StampProjectSource: "marker",
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %q, want %q", k, got[k], v)
		}
	}
	if Host() != "" && got[types.StampHost] != Host() {
		t.Errorf("stamp_host = %q, want %q", got[types.StampHost], Host())
	}

	outside := Capture(t.TempDir(), projects.SourceFallback)
	if _, ok := outside[types.StampRepo]; ok {
		t.Errorf("outside a repo, stamp_repo = %q; want it omitted", outside[types.StampRepo])
	}
	if _, ok := outside[types.StampBranch]; ok {
		t.Error("outside a repo, stamp_branch should be omitted")
	}
}

func TestMergeKeepsExisting(t *testing.T) {
	got := Merge(map[string]string{types.StampHost: "laptop"}, map[string]string{types.StampHost: "server", types.StampCloud: "codespaces"})
	if got[types.StampHost] != "laptop" || got[types.StampCloud] != "codespaces" {
		t.Fatalf("Merge = %v", got)
	}
	if got := Merge(nil, map[string]string{"k": "v"}); got["k"] != "v" {
		t.Fatalf("Merge into nil = %v", got)
	}
}
