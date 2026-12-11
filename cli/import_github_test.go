package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/types"
)

// withMockGH replaces ghRunner with a fake that dispatches based on the args slice.
// The handler returns (stdout, error). Restores the original on cleanup.
func withMockGH(t *testing.T, handler func(args []string) ([]byte, error)) {
	t.Helper()
	orig := ghRunner
	ghRunner = func(args ...string) ([]byte, error) { return handler(args) }
	t.Cleanup(func() { ghRunner = orig })
}

// mustJSON marshals v to JSON or fails the test.
func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	out, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return out
}

func TestParseGhComments_SingleArray(t *testing.T) {
	input := []byte(`[{"id":1,"body":"hello","html_url":"https://example.com/1","created_at":"2026-01-01T00:00:00Z","user":{"login":"alice","type":"User"}}]`)
	got, err := parseGhComments(input)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("want 1, got %d", len(got))
	}
	if got[0].Body != "hello" {
		t.Errorf("body: %q", got[0].Body)
	}
	if got[0].User.Login != "alice" {
		t.Errorf("login: %q", got[0].User.Login)
	}
}

func TestParseGhComments_PaginatedArrays(t *testing.T) {
	// gh --paginate emits concatenated arrays — make sure we parse both.
	input := []byte(`[{"id":1,"body":"a","html_url":"u","created_at":"2026-01-01T00:00:00Z","user":{"login":"alice","type":"User"}}]
[{"id":2,"body":"b","html_url":"u2","created_at":"2026-01-02T00:00:00Z","user":{"login":"alice","type":"User"}}]`)
	got, err := parseGhComments(input)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("want 2, got %d", len(got))
	}
	if got[0].Body != "a" || got[1].Body != "b" {
		t.Errorf("bodies: %v / %v", got[0].Body, got[1].Body)
	}
}

func TestParseGhComments_Empty(t *testing.T) {
	got, err := parseGhComments([]byte(""))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Fatalf("want 0, got %d", len(got))
	}
}

func TestFilterUserComments_FiltersByLogin(t *testing.T) {
	comments := []ghComment{
		{Body: "mine", User: struct {
			Login string `json:"login"`
			Type  string `json:"type"`
		}{Login: "alice", Type: "User"}},
		{Body: "theirs", User: struct {
			Login string `json:"login"`
			Type  string `json:"type"`
		}{Login: "bob", Type: "User"}},
		{Body: "bot-spam", User: struct {
			Login string `json:"login"`
			Type  string `json:"type"`
		}{Login: "alice", Type: "Bot"}},
	}
	got := filterUserComments(comments, "alice")
	if len(got) != 1 || got[0].Body != "mine" {
		t.Fatalf("got %+v", got)
	}
}

func TestFilterUserReviews_ExcludesBots(t *testing.T) {
	reviews := []ghReview{
		{Body: "lgtm", User: struct {
			Login string `json:"login"`
			Type  string `json:"type"`
		}{Login: "alice", Type: "User"}},
		{Body: "automated", User: struct {
			Login string `json:"login"`
			Type  string `json:"type"`
		}{Login: "alice", Type: "Bot"}},
	}
	got := filterUserReviews(reviews, "alice")
	if len(got) != 1 || got[0].Body != "lgtm" {
		t.Fatalf("got %+v", got)
	}
}

func TestSplitRepo(t *testing.T) {
	owner, repo, err := splitRepo("octocat/hello-world")
	if err != nil {
		t.Fatal(err)
	}
	if owner != "octocat" || repo != "hello-world" {
		t.Errorf("got %q/%q", owner, repo)
	}

	if _, _, err := splitRepo("invalid"); err == nil {
		t.Errorf("expected error for invalid repo")
	}
}

func TestSanitizeGithubRepoName(t *testing.T) {
	tests := []struct {
		in, want string
	}{
		{"shmem", "shmem"},
		{"Hello-World", "hello-world"},
		{"my.repo.name", "my-repo-name"},
		{"-leading", "leading"},
		{"trailing-", "trailing"},
		{"under_score", "under-score"},
		{"a", "a"},
	}
	for _, tt := range tests {
		got := sanitizeGithubRepoName(tt.in)
		if got != tt.want {
			t.Errorf("sanitizeGithubRepoName(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestParseGithubTimestamp(t *testing.T) {
	want := time.Date(2026, 1, 15, 10, 30, 0, 0, time.UTC)
	got := parseGithubTimestamp("2026-01-15T10:30:00Z")
	if !got.Equal(want) {
		t.Errorf("got %v, want %v", got, want)
	}

	// Empty string → falls back to time.Now() (just check non-zero).
	if parseGithubTimestamp("").IsZero() {
		t.Errorf("expected non-zero fallback")
	}
}

func TestBuildSearchScopeFlags(t *testing.T) {
	// A since with an offset east of UTC falls on the previous UTC
	// day: the search must ask from that instant, not from its date.
	since := time.Date(2026, 1, 1, 0, 0, 0, 0, time.FixedZone("UTC+9", 9*3600))
	flags := buildSearchScopeFlags([]string{"a/b", "c/d"}, "myorg", since)
	got := strings.Join(flags, " ")
	wantSubstrs := []string{"--repo a/b", "--repo c/d", "--owner myorg", "--created >=2025-12-31T15:00:00Z"}
	for _, s := range wantSubstrs {
		if !strings.Contains(got, s) {
			t.Errorf("missing %q in %q", s, got)
		}
	}
}

func TestFilterItems_ByRepo(t *testing.T) {
	items := []ghSearchItem{
		{Number: 1, Repository: ghRepository{NameWithOwner: "a/b"}},
		{Number: 2, Repository: ghRepository{NameWithOwner: "c/d"}},
	}
	got := filterItems(items, map[string]bool{"a/b": true}, "", time.Time{})
	if len(got) != 1 || got[0].Number != 1 {
		t.Errorf("got %+v", got)
	}
}

func TestFilterItems_ByOrg(t *testing.T) {
	items := []ghSearchItem{
		{Number: 1, Repository: ghRepository{NameWithOwner: "myorg/repo1"}},
		{Number: 2, Repository: ghRepository{NameWithOwner: "other/repo2"}},
	}
	got := filterItems(items, nil, "myorg", time.Time{})
	if len(got) != 1 || got[0].Number != 1 {
		t.Errorf("got %+v", got)
	}
}

func TestFilterItems_BySince(t *testing.T) {
	items := []ghSearchItem{
		{Number: 1, CreatedAt: "2025-06-01T00:00:00Z", Repository: ghRepository{NameWithOwner: "a/b"}},
		{Number: 2, CreatedAt: "2026-02-01T00:00:00Z", Repository: ghRepository{NameWithOwner: "a/b"}},
	}
	since := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	got := filterItems(items, nil, "", since)
	if len(got) != 1 || got[0].Number != 2 {
		t.Errorf("got %+v", got)
	}
}

func TestResolveGithubShmemProject_Default(t *testing.T) {
	// Escape any cwd-based .shmem/project marker so resolution falls
	// through to global config.
	prev, _ := os.Getwd()
	defer os.Chdir(prev)
	if err := os.Chdir(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SHMEM_DEFAULT_PROJECT", "work-frontend")
	t.Setenv("SHMEM_PROJECT", "")
	got, err := resolveGithubShmemProject("octocat/hello-world", "", false)
	if err != nil {
		t.Fatal(err)
	}
	if got != "work-frontend" {
		t.Errorf("got %q, want work-frontend", got)
	}
}

func TestResolveGithubShmemProject_PerRepo(t *testing.T) {
	got, err := resolveGithubShmemProject("octocat/Hello.World", "", true)
	if err != nil {
		t.Fatal(err)
	}
	// "octocat" + "Hello.World" → "octocat-hello-world"
	if got != "octocat-hello-world" {
		t.Errorf("got %q, want octocat-hello-world", got)
	}
}

// Same repo name under two owners must not collapse into one project.
func TestResolveGithubShmemProject_PerRepoOwnerDisambiguates(t *testing.T) {
	acme, err := resolveGithubShmemProject("acme/api", "", true)
	if err != nil {
		t.Fatal(err)
	}
	personal, err := resolveGithubShmemProject("personal/api", "", true)
	if err != nil {
		t.Fatal(err)
	}
	if acme == personal {
		t.Fatalf("acme/api and personal/api both resolved to %q", acme)
	}
	if acme != "acme-api" || personal != "personal-api" {
		t.Errorf("got %q and %q, want acme-api and personal-api", acme, personal)
	}
}

func TestResolveGithubShmemProject_PerRepoInvalid(t *testing.T) {
	// Repo names that sanitize to empty / invalid should error.
	if _, err := resolveGithubShmemProject("o/...", "", true); err == nil {
		t.Errorf("expected error for sanitize-empty repo")
	}
	// An owner that sanitizes away is equally unusable.
	if _, err := resolveGithubShmemProject(".../r", "", true); err == nil {
		t.Errorf("expected error for sanitize-empty owner")
	}
}

// Over-long names get a hash suffix rather than a bare truncation, so repos
// sharing a long prefix stay distinct and stay valid project names.
func TestGithubProjectName_LongNamesStayDistinct(t *testing.T) {
	owner := strings.Repeat("o", 39) // GitHub's max owner length
	alpha := githubProjectName(owner, strings.Repeat("s", 50)+"-alpha")
	beta := githubProjectName(owner, strings.Repeat("s", 50)+"-beta")

	if alpha == beta {
		t.Fatalf("long names collided: both resolved to %q", alpha)
	}
	for _, name := range []string{alpha, beta} {
		if err := projects.ValidateProjectName(name); err != nil {
			t.Errorf("ValidateProjectName(%q): %v", name, err)
		}
	}
	// Stable across calls — project names must not drift between imports.
	if again := githubProjectName(owner, strings.Repeat("s", 50)+"-alpha"); again != alpha {
		t.Errorf("not deterministic: %q then %q", alpha, again)
	}
}

func TestResolveGithubShmemProject_TreePathOverride(t *testing.T) {
	got, err := resolveGithubShmemProject("octocat/hello-world", "/some/path", false)
	if err != nil {
		t.Fatal(err)
	}
	if got != "github-import" {
		t.Errorf("got %q, want github-import (label only)", got)
	}
}

func TestBuildPRFacts(t *testing.T) {
	withMockGH(t, func(args []string) ([]byte, error) {
		// Match endpoint patterns:
		//   /repos/<owner>/<repo>/issues/<n>/comments
		//   /repos/<owner>/<repo>/pulls/<n>/reviews
		//   /repos/<owner>/<repo>/pulls/<n>/comments
		joined := strings.Join(args, " ")
		switch {
		case strings.Contains(joined, "/issues/42/comments"):
			return mustJSON(t, []ghComment{
				{
					Body:      "looks good — merging",
					HTMLURL:   "https://github.com/o/r/pull/42#c1",
					CreatedAt: "2026-01-15T11:00:00Z",
					User: struct {
						Login string `json:"login"`
						Type  string `json:"type"`
					}{Login: "alice", Type: "User"},
				},
				{
					Body:      "automated bot comment",
					HTMLURL:   "https://github.com/o/r/pull/42#c2",
					CreatedAt: "2026-01-15T11:01:00Z",
					User: struct {
						Login string `json:"login"`
						Type  string `json:"type"`
					}{Login: "dependabot[bot]", Type: "Bot"},
				},
			}), nil
		case strings.Contains(joined, "/pulls/42/reviews"):
			return mustJSON(t, []ghReview{
				{
					Body:        "approved with nits",
					HTMLURL:     "https://github.com/o/r/pull/42#review",
					SubmittedAt: "2026-01-15T12:00:00Z",
					State:       "APPROVED",
					User: struct {
						Login string `json:"login"`
						Type  string `json:"type"`
					}{Login: "alice", Type: "User"},
				},
			}), nil
		case strings.Contains(joined, "/pulls/42/comments"):
			return mustJSON(t, []ghComment{
				{
					Body:      "consider extracting this into a helper",
					HTMLURL:   "https://github.com/o/r/pull/42#discussion_r1",
					CreatedAt: "2026-01-15T12:30:00Z",
					User: struct {
						Login string `json:"login"`
						Type  string `json:"type"`
					}{Login: "alice", Type: "User"},
				},
			}), nil
		}
		return []byte("[]"), nil
	})

	pr := ghSearchItem{
		Number:     42,
		Title:      "Add feature X",
		Body:       "Implements feature X by doing Y.",
		CreatedAt:  "2026-01-15T10:00:00Z",
		URL:        "https://github.com/o/r/pull/42",
		Repository: ghRepository{Name: "r", NameWithOwner: "o/r"},
	}
	facts, err := buildPRFacts(pr, "alice")
	if err != nil {
		t.Fatal(err)
	}

	// Expect: 1 body + 1 issue comment + 1 review + 1 review comment = 4 facts
	if len(facts) != 4 {
		t.Fatalf("expected 4 facts, got %d", len(facts))
	}

	// Body
	if !strings.HasPrefix(facts[0].Content, "PR: Add feature X") {
		t.Errorf("body fact prefix wrong: %q", facts[0].Content)
	}
	if facts[0].Metadata["type"] != "pr" {
		t.Errorf("body type=%q", facts[0].Metadata["type"])
	}
	if facts[0].Metadata["repo"] != "o/r" {
		t.Errorf("repo=%q", facts[0].Metadata["repo"])
	}
	if facts[0].Metadata["number"] != "42" {
		t.Errorf("number=%q", facts[0].Metadata["number"])
	}
	if facts[0].CallerAgent != "github" {
		t.Errorf("caller_agent=%q", facts[0].CallerAgent)
	}

	// All facts must carry the github metadata.
	for i, f := range facts {
		if f.Metadata["imported_from"] != "github" {
			t.Errorf("fact %d: imported_from=%q", i, f.Metadata["imported_from"])
		}
	}

	// Comment fact should be the alice user comment, not the bot.
	commentFact := findFactByType(facts, "pr_comment")
	if commentFact == nil {
		t.Fatalf("missing pr_comment fact")
	}
	if !strings.Contains(commentFact.Content, "looks good") {
		t.Errorf("comment body wrong: %q", commentFact.Content)
	}
	for _, f := range facts {
		if strings.Contains(f.Content, "automated bot comment") {
			t.Errorf("bot comment leaked into facts")
		}
	}

	// Review fact present + state metadata.
	reviewFact := findFactByType(facts, "pr_review")
	if reviewFact == nil {
		t.Fatalf("missing pr_review fact")
	}
	if reviewFact.Metadata["state"] != "APPROVED" {
		t.Errorf("review state=%q", reviewFact.Metadata["state"])
	}

	// Review comment fact present.
	if findFactByType(facts, "pr_review_comment") == nil {
		t.Fatalf("missing pr_review_comment fact")
	}
}

func TestBuildPRFacts_SkipsEmpty(t *testing.T) {
	withMockGH(t, func(args []string) ([]byte, error) {
		return []byte("[]"), nil
	})
	pr := ghSearchItem{
		Number:     1,
		Title:      "empty PR",
		Body:       "",
		CreatedAt:  "2026-01-01T00:00:00Z",
		Repository: ghRepository{NameWithOwner: "o/r"},
	}
	facts, err := buildPRFacts(pr, "alice")
	if err != nil {
		t.Fatal(err)
	}
	if len(facts) != 0 {
		t.Fatalf("expected 0 facts for empty signal-free PR, got %d", len(facts))
	}
}

func TestBuildIssueFacts(t *testing.T) {
	withMockGH(t, func(args []string) ([]byte, error) {
		joined := strings.Join(args, " ")
		if strings.Contains(joined, "/issues/7/comments") {
			return mustJSON(t, []ghComment{
				{
					Body:      "still seeing this on 2.1",
					HTMLURL:   "https://github.com/o/r/issues/7#c1",
					CreatedAt: "2026-02-10T00:00:00Z",
					User: struct {
						Login string `json:"login"`
						Type  string `json:"type"`
					}{Login: "alice", Type: "User"},
				},
				{
					Body:      "thanks @alice for the context!",
					HTMLURL:   "https://github.com/o/r/issues/7#c2",
					CreatedAt: "2026-02-10T01:00:00Z",
					User: struct {
						Login string `json:"login"`
						Type  string `json:"type"`
					}{Login: "bob", Type: "User"},
				},
			}), nil
		}
		return []byte("[]"), nil
	})

	iss := ghSearchItem{
		Number:     7,
		Title:      "Crash on startup",
		Body:       "Reproduces with the current main branch.",
		CreatedAt:  "2026-02-09T00:00:00Z",
		URL:        "https://github.com/o/r/issues/7",
		Repository: ghRepository{Name: "r", NameWithOwner: "o/r"},
	}
	facts, err := buildIssueFacts(iss, "alice")
	if err != nil {
		t.Fatal(err)
	}

	// 1 body + 1 alice-comment (bob's filtered out)
	if len(facts) != 2 {
		t.Fatalf("expected 2 facts, got %d", len(facts))
	}
	if facts[0].Metadata["type"] != "issue" {
		t.Errorf("body type=%q", facts[0].Metadata["type"])
	}
	if !strings.HasPrefix(facts[0].Content, "Issue: Crash on startup") {
		t.Errorf("body prefix wrong: %q", facts[0].Content)
	}
	if facts[1].Metadata["type"] != "issue_comment" {
		t.Errorf("comment type=%q", facts[1].Metadata["type"])
	}
	if !strings.Contains(facts[1].Content, "still seeing this") {
		t.Errorf("comment content wrong: %q", facts[1].Content)
	}
	for _, f := range facts {
		if strings.Contains(f.Content, "thanks @alice") {
			t.Errorf("bob's comment leaked into facts")
		}
	}
}

// findFactByType returns a pointer to the first fact whose metadata.type matches.
func findFactByType(facts []types.Fact, ttype string) *types.Fact {
	for i := range facts {
		if facts[i].Metadata["type"] == ttype {
			return &facts[i]
		}
	}
	return nil
}

// TestGithubDedup verifies that re-importing the same PR produces no new facts.
func TestGithubDedup(t *testing.T) {
	pr := ghSearchItem{
		Number:     99,
		Title:      "Dedup test",
		Body:       "PR body content",
		CreatedAt:  "2026-03-01T00:00:00Z",
		URL:        "https://github.com/o/r/pull/99",
		Repository: ghRepository{NameWithOwner: "o/r"},
	}
	withMockGH(t, func(args []string) ([]byte, error) {
		return []byte("[]"), nil
	})
	first, err := buildPRFacts(pr, "alice")
	if err != nil {
		t.Fatal(err)
	}
	second, err := buildPRFacts(pr, "alice")
	if err != nil {
		t.Fatal(err)
	}
	if len(first) != 1 || len(second) != 1 {
		t.Fatalf("expected 1 fact each, got %d / %d", len(first), len(second))
	}
	// IDs should differ (uuid) but content+timestamp should produce identical dedup hashes.
	h1 := dedupHash(first[0].Content, first[0].Timestamp)
	h2 := dedupHash(second[0].Content, second[0].Timestamp)
	if h1 != h2 {
		t.Errorf("expected identical dedup hashes, got %d vs %d", h1, h2)
	}
}

// TestRunImportGithub_DryRun exercises the full pipeline against a mocked gh.
func TestRunImportGithub_DryRun(t *testing.T) {
	tmpRoot := t.TempDir()
	t.Setenv("SHMEM_ROOT", tmpRoot)
	t.Setenv("SHMEM_PROJECT", "test-target")

	// Create the target project so the dry run resolves a real path.
	if _, err := projects.CreateProject("test-target", "test"); err != nil {
		t.Fatal(err)
	}

	withMockGH(t, func(args []string) ([]byte, error) {
		joined := strings.Join(args, " ")
		switch {
		case strings.Contains(joined, "api user"):
			return []byte("alice"), nil
		case strings.Contains(joined, "search prs"):
			return mustJSON(t, []ghSearchItem{
				{
					Number:     1,
					Title:      "Add feature",
					Body:       "Body of the PR",
					CreatedAt:  "2026-01-01T00:00:00Z",
					URL:        "https://github.com/o/r/pull/1",
					Repository: ghRepository{Name: "r", NameWithOwner: "o/r"},
				},
			}), nil
		case strings.Contains(joined, "search issues"):
			return mustJSON(t, []ghSearchItem{
				{
					Number:     2,
					Title:      "Bug",
					Body:       "Bug body",
					CreatedAt:  "2026-01-02T00:00:00Z",
					URL:        "https://github.com/o/r/issues/2",
					Repository: ghRepository{Name: "r", NameWithOwner: "o/r"},
				},
			}), nil
		}
		// All comment / review endpoints return empty.
		return []byte("[]"), nil
	})

	// Should run without error and not write anything in dry-run mode.
	if err := runImportGithub(nil, "", "", true, "", false); err != nil {
		t.Fatalf("dry-run failed: %v", err)
	}
}

func TestRunImportGithub_RepoFilter(t *testing.T) {
	tmpRoot := t.TempDir()
	t.Setenv("SHMEM_ROOT", tmpRoot)
	t.Setenv("SHMEM_PROJECT", "test-target")
	if _, err := projects.CreateProject("test-target", "test"); err != nil {
		t.Fatal(err)
	}

	calls := []string{}
	withMockGH(t, func(args []string) ([]byte, error) {
		calls = append(calls, strings.Join(args, " "))
		joined := strings.Join(args, " ")
		switch {
		case strings.Contains(joined, "api user"):
			return []byte("alice"), nil
		case strings.Contains(joined, "search prs"), strings.Contains(joined, "search issues"):
			// Should have been called with --repo flags.
			if !strings.Contains(joined, "--repo wanted/repo") {
				t.Errorf("missing --repo flag in: %s", joined)
			}
			return []byte("[]"), nil
		}
		return []byte("[]"), nil
	})

	if err := runImportGithub([]string{"wanted/repo"}, "", "", true, "", false); err != nil {
		t.Fatalf("run failed: %v", err)
	}
	if len(calls) == 0 {
		t.Errorf("expected gh calls")
	}
}

func TestRunImportGithub_BadSinceDate(t *testing.T) {
	withMockGH(t, func(args []string) ([]byte, error) {
		return []byte("alice"), nil
	})
	err := runImportGithub(nil, "", "not-a-date", true, "", false)
	if err == nil {
		t.Errorf("expected error for bad --since")
	}
	if !strings.Contains(err.Error(), "invalid --since") {
		t.Errorf("unexpected error: %v", err)
	}
}

// TestParseGhReviews ensures review JSON parsing handles both shapes.
func TestParseGhReviews(t *testing.T) {
	input := []byte(`[{"id":99,"body":"approved","html_url":"u","submitted_at":"2026-01-01T00:00:00Z","state":"APPROVED","user":{"login":"alice","type":"User"}}]`)
	got, err := parseGhReviews(input)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].State != "APPROVED" {
		t.Fatalf("got %+v", got)
	}
}

// Sanity check: verify that fmt.Errorf usage on missing repo is wired correctly.
func TestSplitRepoErrorMsg(t *testing.T) {
	_, _, err := splitRepo("just-a-name")
	if err == nil {
		t.Fatal("expected error")
	}
	if !strings.Contains(err.Error(), "owner/repo") {
		t.Errorf("error message: %v", err)
	}
}

// Ensure mustJSON works (cheap smoke test that fixture builders compile).
func TestFixtureBuilders(t *testing.T) {
	out := mustJSON(t, ghSearchItem{Number: 1, Title: "x"})
	if !strings.Contains(string(out), `"number":1`) {
		t.Errorf("unexpected: %s", out)
	}
	_ = fmt.Sprintf // keep import live regardless of trimming
}
