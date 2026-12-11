package cli

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strings"
	"time"

	"github.com/second-moment-ai/shmem/internal/ignore"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/types"
)

// ghRunner runs a `gh` subprocess and returns its stdout. Overridable in tests.
var ghRunner = runGH

// runGH invokes the `gh` CLI with the given args and returns stdout.
func runGH(args ...string) ([]byte, error) {
	cmd := exec.Command("gh", args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("gh %s: %w (%s)", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return stdout.Bytes(), nil
}

// ghRepository is the repository field returned by `gh search`.
type ghRepository struct {
	Name          string `json:"name"`
	NameWithOwner string `json:"nameWithOwner"`
}

// ghSearchItem is a PR or issue from `gh search prs/issues`.
type ghSearchItem struct {
	Number     int          `json:"number"`
	Title      string       `json:"title"`
	Body       string       `json:"body"`
	CreatedAt  string       `json:"createdAt"`
	URL        string       `json:"url"`
	Repository ghRepository `json:"repository"`
	State      string       `json:"state,omitempty"`
}

// ghComment is an issue or review comment from the REST API.
type ghComment struct {
	ID        int64  `json:"id"`
	Body      string `json:"body"`
	HTMLURL   string `json:"html_url"`
	CreatedAt string `json:"created_at"`
	User      struct {
		Login string `json:"login"`
		Type  string `json:"type"`
	} `json:"user"`
}

// ghReview is a PR review from the REST API. Same shape as ghComment but uses submitted_at.
type ghReview struct {
	ID          int64  `json:"id"`
	Body        string `json:"body"`
	HTMLURL     string `json:"html_url"`
	SubmittedAt string `json:"submitted_at"`
	State       string `json:"state"`
	User        struct {
		Login string `json:"login"`
		Type  string `json:"type"`
	} `json:"user"`
}

// runImportGithub imports the authenticated user's GitHub PRs, issues, and comments
// into shmem.
//
// repoFilters: if non-empty, only items in these "owner/repo" strings are imported.
// orgFilter: if non-empty, only items whose repo owner matches this org are imported.
// since: only items created on or after this time are imported (zero = no filter).
// dryRun: if true, no DB writes are performed.
// targetProject: optional override of the target shmem project path.
// perRepo: if true, each GitHub repo gets its own shmem project (named "owner-repo").
func runImportGithub(repoFilters []string, orgFilter, sinceStr string, dryRun bool, targetProject string, perRepo bool) error {
	// Parse --since
	var since time.Time
	if sinceStr != "" {
		var err error
		since, err = parseTimeArg(sinceStr)
		if err != nil {
			return fmt.Errorf("invalid --since: %w", err)
		}
	}

	// Verify gh is available and authenticated. "Not installed" or "not
	// authenticated" isn't an error — it just means GitHub history can't
	// be imported on this machine right now, which is normal in a fresh
	// container or for users who haven't run `gh auth login`. Print a
	// friendly note and exit cleanly so the manifest's source-detection
	// sweep reads uniform exit code 0 across all importers.
	login, err := getGithubLogin()
	if err != nil {
		fmt.Fprintf(os.Stderr, "GitHub CLI not available or not authenticated. Run `gh auth login` to import GitHub history. Nothing to import.\n")
		return nil
	}
	fmt.Fprintf(os.Stderr, "Authenticated as @%s\n", login)

	repoSet := make(map[string]bool)
	for _, r := range repoFilters {
		repoSet[strings.ToLower(strings.TrimSpace(r))] = true
	}

	// Fetch authored PRs and issues
	fmt.Fprintf(os.Stderr, "Searching authored PRs...\n")
	prs, err := searchAuthoredPRs(repoFilters, orgFilter, since)
	if err != nil {
		return fmt.Errorf("search PRs: %w", err)
	}
	fmt.Fprintf(os.Stderr, "  Found %d PRs\n", len(prs))

	fmt.Fprintf(os.Stderr, "Searching authored issues...\n")
	issues, err := searchAuthoredIssues(repoFilters, orgFilter, since)
	if err != nil {
		return fmt.Errorf("search issues: %w", err)
	}
	fmt.Fprintf(os.Stderr, "  Found %d issues\n", len(issues))

	// Apply additional client-side filtering for repo/org (search filters are best-effort).
	prs = filterItems(prs, repoSet, orgFilter, since)
	issues = filterItems(issues, repoSet, orgFilter, since)

	// Build per-item facts: PR/issue body + user comments (and reviews for PRs).
	type itemFacts struct {
		repo  string // "owner/repo"
		facts []types.Fact
	}

	var allItemFacts []itemFacts
	processed := 0
	totalItems := len(prs) + len(issues)
	startedAt := time.Now()

	emitProgress := func() {
		if processed == 0 {
			return
		}
		elapsed := time.Since(startedAt).Seconds()
		rate := float64(processed) / elapsed
		fmt.Fprintf(os.Stderr, "  Processed %d/%d items (%.1f/sec)\n", processed, totalItems, rate)
	}

	// Process PRs (one bag of facts per PR including reviews/comments authored by user).
	for _, pr := range prs {
		facts, err := buildPRFacts(pr, login)
		if err != nil {
			fmt.Fprintf(os.Stderr, "  Warning: %s#%d: %v\n", pr.Repository.NameWithOwner, pr.Number, err)
		}
		if len(facts) > 0 {
			allItemFacts = append(allItemFacts, itemFacts{repo: pr.Repository.NameWithOwner, facts: facts})
		}
		processed++
		if processed%25 == 0 {
			emitProgress()
		}
	}

	// Process issues.
	for _, iss := range issues {
		facts, err := buildIssueFacts(iss, login)
		if err != nil {
			fmt.Fprintf(os.Stderr, "  Warning: %s#%d: %v\n", iss.Repository.NameWithOwner, iss.Number, err)
		}
		if len(facts) > 0 {
			allItemFacts = append(allItemFacts, itemFacts{repo: iss.Repository.NameWithOwner, facts: facts})
		}
		processed++
		if processed%25 == 0 {
			emitProgress()
		}
	}

	emitProgress()

	if len(allItemFacts) == 0 {
		fmt.Fprintf(os.Stderr, "Nothing to import.\n")
		return nil
	}

	// Group facts by destination shmem project.
	byShmemProject := make(map[string][]types.Fact)
	repoToProject := make(map[string]string)

	for _, item := range allItemFacts {
		shmemProject, err := resolveGithubShmemProject(item.repo, targetProject, perRepo)
		if err != nil {
			fmt.Fprintf(os.Stderr, "  Warning: skipping %s: %v\n", item.repo, err)
			continue
		}
		byShmemProject[shmemProject] = append(byShmemProject[shmemProject], item.facts...)
		repoToProject[item.repo] = shmemProject
	}

	// Sort project keys for deterministic output.
	keys := make([]string, 0, len(byShmemProject))
	for k := range byShmemProject {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	totalImported := 0
	totalDupes := 0
	// importedByProject tracks newly-imported fact counts per shmem project
	// tag (dupes excluded). Drives the post-import orientation hint, same as
	// the per-agent importers.
	importedByProject := make(map[string]int)

	sink, _, err := openUnifiedImportSink(dryRun)
	if err != nil {
		return err
	}
	defer sink.Close()

	for _, shmemProject := range keys {
		facts := byShmemProject[shmemProject]

		// Per-project tag .shmemignore — different repos can have
		// different rules (e.g. tighter for work, looser for personal).
		matcher, err := ignore.LoadForProjectTag(shmemProject)
		if err != nil {
			matcher = ignore.Builtin() // a broken file still gets the built-in rules
		}

		// Filter facts through .shmemignore.
		var filtered []types.Fact
		for _, f := range facts {
			content := f.Content
			if matcher != nil {
				applied, err := matcher.Apply(content)
				if err != nil || strings.TrimSpace(applied) == "" {
					continue
				}
				content = applied
			}
			f.Content = content
			filtered = append(filtered, f)
		}

		if len(filtered) == 0 {
			continue
		}

		newCount, dupeCount, err := sink.AddBatch(shmemProject, filtered, dryRun)
		if err != nil {
			return err
		}

		if dryRun {
			fmt.Fprintf(os.Stderr, "  github -> project=%s: %d facts\n", shmemProject, newCount)
		} else {
			fmt.Fprintf(os.Stderr, "  project=%s: %d imported, %d duplicates\n", shmemProject, newCount, dupeCount)
		}
		totalImported += newCount
		totalDupes += dupeCount
		importedByProject[shmemProject] += newCount
	}

	if dryRun {
		fmt.Fprintf(os.Stderr, "Dry run: would import %d facts across %d %s\n",
			totalImported, len(keys), plural(len(keys), "project", "projects"))
	} else {
		fmt.Fprintf(os.Stderr, "Done: %d facts imported, %d duplicates skipped across %d %s\n",
			totalImported, totalDupes, len(keys), plural(len(keys), "project", "projects"))

		// Parity with the per-agent importers: orient the user to what they
		// just wrote into vs. the project their cwd resolves to.
		printPostImportOrientation(os.Stderr, sink.Counts(), importedByProject, projects.GetCurrentProject())
	}
	return nil
}

// getGithubLogin returns the authenticated user's login.
func getGithubLogin() (string, error) {
	out, err := ghRunner("api", "user", "--jq", ".login")
	if err != nil {
		return "", err
	}
	login := strings.TrimSpace(string(out))
	if login == "" {
		return "", fmt.Errorf("empty login from gh api user")
	}
	return login, nil
}

// searchAuthoredPRs uses `gh search prs` to find PRs authored by the current user.
func searchAuthoredPRs(repoFilters []string, orgFilter string, since time.Time) ([]ghSearchItem, error) {
	args := []string{
		"search", "prs",
		"--author=@me",
		"--json", "number,title,body,createdAt,url,repository,state",
		"--limit", "1000",
	}
	args = append(args, buildSearchScopeFlags(repoFilters, orgFilter, since)...)
	return runGHSearch(args)
}

// searchAuthoredIssues uses `gh search issues` to find issues authored by the current user.
func searchAuthoredIssues(repoFilters []string, orgFilter string, since time.Time) ([]ghSearchItem, error) {
	args := []string{
		"search", "issues",
		"--author=@me",
		"--json", "number,title,body,createdAt,url,repository,state",
		"--limit", "1000",
	}
	args = append(args, buildSearchScopeFlags(repoFilters, orgFilter, since)...)
	return runGHSearch(args)
}

// buildSearchScopeFlags builds scope flags for gh search.
func buildSearchScopeFlags(repoFilters []string, orgFilter string, since time.Time) []string {
	var flags []string
	for _, r := range repoFilters {
		flags = append(flags, "--repo", r)
	}
	if orgFilter != "" {
		flags = append(flags, "--owner", orgFilter)
	}
	if !since.IsZero() {
		// GitHub reads a bare date in the qualifier as UTC, so send the
		// exact instant: since may be local midnight.
		flags = append(flags, "--created", ">="+since.UTC().Format("2006-01-02T15:04:05Z"))
	}
	return flags
}

// runGHSearch runs a `gh search ...` command and parses its JSON output.
func runGHSearch(args []string) ([]ghSearchItem, error) {
	out, err := ghRunner(args...)
	if err != nil {
		return nil, err
	}
	if len(bytes.TrimSpace(out)) == 0 {
		return nil, nil
	}
	var items []ghSearchItem
	if err := json.Unmarshal(out, &items); err != nil {
		return nil, fmt.Errorf("parse gh search output: %w", err)
	}
	return items, nil
}

// filterItems applies client-side filters that the search API may not have honored.
func filterItems(items []ghSearchItem, repoSet map[string]bool, orgFilter string, since time.Time) []ghSearchItem {
	var out []ghSearchItem
	for _, item := range items {
		if len(repoSet) > 0 {
			if !repoSet[strings.ToLower(item.Repository.NameWithOwner)] {
				continue
			}
		}
		if orgFilter != "" {
			owner := strings.SplitN(item.Repository.NameWithOwner, "/", 2)[0]
			if !strings.EqualFold(owner, orgFilter) {
				continue
			}
		}
		if !since.IsZero() {
			if t, err := time.Parse(time.RFC3339, item.CreatedAt); err == nil && t.Before(since) {
				continue
			}
		}
		out = append(out, item)
	}
	return out
}

// buildPRFacts converts a PR + its user-authored review/comments into shmem facts.
func buildPRFacts(pr ghSearchItem, login string) ([]types.Fact, error) {
	owner, repo, err := splitRepo(pr.Repository.NameWithOwner)
	if err != nil {
		return nil, err
	}

	// Fetch issue-style comments and reviews (and review threads) on the PR.
	comments, _ := fetchIssueComments(owner, repo, pr.Number)
	reviews, _ := fetchPRReviews(owner, repo, pr.Number)
	reviewComments, _ := fetchPRReviewComments(owner, repo, pr.Number)

	userComments := filterUserComments(comments, login)
	userReviews := filterUserReviews(reviews, login)
	userReviewComments := filterUserComments(reviewComments, login)

	// Skip empty PRs that also have no user-authored content.
	if strings.TrimSpace(pr.Body) == "" && len(userComments) == 0 && len(userReviews) == 0 && len(userReviewComments) == 0 {
		return nil, nil
	}

	repoFull := pr.Repository.NameWithOwner
	callerUser := os.Getenv("SHMEM_CALLER_USER")
	var facts []types.Fact

	// Body fact.
	if strings.TrimSpace(pr.Body) != "" {
		facts = append(facts, types.Fact{
			ID:          types.NewFactID(),
			Content:     fmt.Sprintf("PR: %s\n\n%s", pr.Title, pr.Body),
			Source:      types.SourceUser,
			Timestamp:   parseGithubTimestamp(pr.CreatedAt),
			CallerUser:  callerUser,
			CallerAgent: "github",
			Metadata: map[string]string{
				"imported_from": "github",
				"repo":          repoFull,
				"number":        fmt.Sprintf("%d", pr.Number),
				"type":          "pr",
				"url":           pr.URL,
			},
		})
	}

	// Issue-style comments.
	for _, c := range userComments {
		if strings.TrimSpace(c.Body) == "" {
			continue
		}
		facts = append(facts, types.Fact{
			ID:          types.NewFactID(),
			Content:     c.Body,
			Source:      types.SourceUser,
			Timestamp:   parseGithubTimestamp(c.CreatedAt),
			CallerUser:  callerUser,
			CallerAgent: "github",
			Metadata: map[string]string{
				"imported_from": "github",
				"repo":          repoFull,
				"parent_type":   "pr",
				"parent_number": fmt.Sprintf("%d", pr.Number),
				"type":          "pr_comment",
				"url":           c.HTMLURL,
			},
		})
	}

	// Review threads.
	for _, r := range userReviews {
		if strings.TrimSpace(r.Body) == "" {
			continue
		}
		facts = append(facts, types.Fact{
			ID:          types.NewFactID(),
			Content:     r.Body,
			Source:      types.SourceUser,
			Timestamp:   parseGithubTimestamp(r.SubmittedAt),
			CallerUser:  callerUser,
			CallerAgent: "github",
			Metadata: map[string]string{
				"imported_from": "github",
				"repo":          repoFull,
				"parent_type":   "pr",
				"parent_number": fmt.Sprintf("%d", pr.Number),
				"type":          "pr_review",
				"state":         r.State,
				"url":           r.HTMLURL,
			},
		})
	}

	// Inline review comments (the threaded line-level comments).
	for _, c := range userReviewComments {
		if strings.TrimSpace(c.Body) == "" {
			continue
		}
		facts = append(facts, types.Fact{
			ID:          types.NewFactID(),
			Content:     c.Body,
			Source:      types.SourceUser,
			Timestamp:   parseGithubTimestamp(c.CreatedAt),
			CallerUser:  callerUser,
			CallerAgent: "github",
			Metadata: map[string]string{
				"imported_from": "github",
				"repo":          repoFull,
				"parent_type":   "pr",
				"parent_number": fmt.Sprintf("%d", pr.Number),
				"type":          "pr_review_comment",
				"url":           c.HTMLURL,
			},
		})
	}

	return facts, nil
}

// buildIssueFacts converts an issue + its user-authored comments into facts.
func buildIssueFacts(iss ghSearchItem, login string) ([]types.Fact, error) {
	owner, repo, err := splitRepo(iss.Repository.NameWithOwner)
	if err != nil {
		return nil, err
	}

	comments, _ := fetchIssueComments(owner, repo, iss.Number)
	userComments := filterUserComments(comments, login)

	if strings.TrimSpace(iss.Body) == "" && len(userComments) == 0 {
		return nil, nil
	}

	repoFull := iss.Repository.NameWithOwner
	callerUser := os.Getenv("SHMEM_CALLER_USER")
	var facts []types.Fact

	if strings.TrimSpace(iss.Body) != "" {
		facts = append(facts, types.Fact{
			ID:          types.NewFactID(),
			Content:     fmt.Sprintf("Issue: %s\n\n%s", iss.Title, iss.Body),
			Source:      types.SourceUser,
			Timestamp:   parseGithubTimestamp(iss.CreatedAt),
			CallerUser:  callerUser,
			CallerAgent: "github",
			Metadata: map[string]string{
				"imported_from": "github",
				"repo":          repoFull,
				"number":        fmt.Sprintf("%d", iss.Number),
				"type":          "issue",
				"url":           iss.URL,
			},
		})
	}

	for _, c := range userComments {
		if strings.TrimSpace(c.Body) == "" {
			continue
		}
		facts = append(facts, types.Fact{
			ID:          types.NewFactID(),
			Content:     c.Body,
			Source:      types.SourceUser,
			Timestamp:   parseGithubTimestamp(c.CreatedAt),
			CallerUser:  callerUser,
			CallerAgent: "github",
			Metadata: map[string]string{
				"imported_from": "github",
				"repo":          repoFull,
				"parent_type":   "issue",
				"parent_number": fmt.Sprintf("%d", iss.Number),
				"type":          "issue_comment",
				"url":           c.HTMLURL,
			},
		})
	}

	return facts, nil
}

// fetchIssueComments fetches all comments on an issue or PR via the REST API.
// Note: the issues comments endpoint covers comments on PRs too (since PRs are issues
// in GitHub's data model), but does NOT cover review threads or line-level review comments.
func fetchIssueComments(owner, repo string, number int) ([]ghComment, error) {
	endpoint := fmt.Sprintf("/repos/%s/%s/issues/%d/comments", owner, repo, number)
	out, err := ghRunner("api", "--paginate", endpoint)
	if err != nil {
		return nil, err
	}
	return parseGhComments(out)
}

// fetchPRReviews fetches the review threads on a PR.
func fetchPRReviews(owner, repo string, number int) ([]ghReview, error) {
	endpoint := fmt.Sprintf("/repos/%s/%s/pulls/%d/reviews", owner, repo, number)
	out, err := ghRunner("api", "--paginate", endpoint)
	if err != nil {
		return nil, err
	}
	return parseGhReviews(out)
}

// fetchPRReviewComments fetches inline review comments (line-level) on a PR.
func fetchPRReviewComments(owner, repo string, number int) ([]ghComment, error) {
	endpoint := fmt.Sprintf("/repos/%s/%s/pulls/%d/comments", owner, repo, number)
	out, err := ghRunner("api", "--paginate", endpoint)
	if err != nil {
		return nil, err
	}
	return parseGhComments(out)
}

// parseGhComments parses gh's comment JSON. With --paginate, gh emits multiple
// JSON arrays concatenated; handle both shapes.
func parseGhComments(out []byte) ([]ghComment, error) {
	out = bytes.TrimSpace(out)
	if len(out) == 0 {
		return nil, nil
	}
	// Try single-array decode first.
	var single []ghComment
	if err := json.Unmarshal(out, &single); err == nil {
		return single, nil
	}
	// Fallback: decode a stream of arrays.
	dec := json.NewDecoder(bytes.NewReader(out))
	var all []ghComment
	for dec.More() {
		var batch []ghComment
		if err := dec.Decode(&batch); err != nil {
			return nil, fmt.Errorf("parse paginated comments: %w", err)
		}
		all = append(all, batch...)
	}
	return all, nil
}

// parseGhReviews parses paginated review JSON.
func parseGhReviews(out []byte) ([]ghReview, error) {
	out = bytes.TrimSpace(out)
	if len(out) == 0 {
		return nil, nil
	}
	var single []ghReview
	if err := json.Unmarshal(out, &single); err == nil {
		return single, nil
	}
	dec := json.NewDecoder(bytes.NewReader(out))
	var all []ghReview
	for dec.More() {
		var batch []ghReview
		if err := dec.Decode(&batch); err != nil {
			return nil, fmt.Errorf("parse paginated reviews: %w", err)
		}
		all = append(all, batch...)
	}
	return all, nil
}

// filterUserComments retains only comments authored by `login` and excludes bots.
func filterUserComments(comments []ghComment, login string) []ghComment {
	var out []ghComment
	for _, c := range comments {
		if !strings.EqualFold(c.User.Login, login) {
			continue
		}
		if strings.EqualFold(c.User.Type, "Bot") {
			continue
		}
		out = append(out, c)
	}
	return out
}

// filterUserReviews retains only reviews authored by `login` and excludes bots.
func filterUserReviews(reviews []ghReview, login string) []ghReview {
	var out []ghReview
	for _, r := range reviews {
		if !strings.EqualFold(r.User.Login, login) {
			continue
		}
		if strings.EqualFold(r.User.Type, "Bot") {
			continue
		}
		out = append(out, r)
	}
	return out
}

// splitRepo splits "owner/repo" into its parts.
func splitRepo(full string) (string, string, error) {
	parts := strings.SplitN(full, "/", 2)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", fmt.Errorf("invalid repo %q (want owner/repo)", full)
	}
	return parts[0], parts[1], nil
}

// resolveGithubShmemProject decides which shmem project a repo's facts go into.
//
//   - If targetProject is set, all repos go to the same DB (targetProject wins; project name is
//     a label).
//   - If perRepo is true, "owner-repo" (lowercase, sanitized) becomes the project name.
//   - Otherwise, all GitHub facts land in the current shmem project.
func resolveGithubShmemProject(repoFull string, targetProject string, perRepo bool) (string, error) {
	if perRepo {
		owner, repo, err := splitRepo(repoFull)
		if err != nil {
			return "", err
		}
		name := githubProjectName(owner, repo)
		if err := projects.ValidateProjectName(name); err != nil {
			return "", fmt.Errorf("repo %q produces invalid project name %q: %w", repoFull, name, err)
		}
		return name, nil
	}
	if targetProject != "" {
		// targetProject wins — name is just for log output.
		return "github-import", nil
	}
	return projects.GetCurrentProject(), nil
}

// githubProjectName builds the --per-repo shmem project name for a GitHub repo.
//
// The owner is part of the name so that same-named repos under different
// owners ("acme/api" and "personal/api") land in separate projects instead of
// silently merging into one.
//
// GitHub permits owner+repo longer than shmem's MaxNameLength. Plain
// truncation would reintroduce the collision this function exists to prevent
// (a long shared org prefix with "…/service-alpha" and "…/service-beta"), so
// an over-long name is truncated and given a short deterministic hash suffix.
// The suffix is derived from the full "owner/repo" and so is stable across
// runs — project names must not drift between imports.
//
// Returns "" when either half sanitizes away entirely; the caller's
// ValidateProjectName turns that into an error.
func githubProjectName(owner, repo string) string {
	o := sanitizeGithubRepoName(owner)
	r := sanitizeGithubRepoName(repo)
	if o == "" || r == "" {
		return ""
	}

	name := o + "-" + r
	if len(name) <= projects.MaxNameLength {
		return name
	}

	sum := sha256.Sum256([]byte(owner + "/" + repo))
	suffix := "-" + hex.EncodeToString(sum[:])[:8]
	head := strings.TrimRight(name[:projects.MaxNameLength-len(suffix)], "-")
	return head + suffix
}

// sanitizeGithubRepoName normalizes a GitHub repo name into a valid shmem project name.
// Lowercases, replaces invalid runes with hyphens, collapses repeats, trims, length-caps.
func sanitizeGithubRepoName(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	var b strings.Builder
	prevHyphen := true
	for _, r := range s {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			b.WriteRune(r)
			prevHyphen = false
		default:
			if !prevHyphen {
				b.WriteRune('-')
				prevHyphen = true
			}
		}
	}
	out := strings.Trim(b.String(), "-")
	if len(out) > projects.MaxNameLength {
		out = out[:projects.MaxNameLength]
		out = strings.TrimRight(out, "-")
	}
	return out
}

// parseGithubTimestamp parses the various timestamp formats GitHub uses.
func parseGithubTimestamp(s string) time.Time {
	if s == "" {
		return time.Now()
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t
	}
	return time.Now()
}
