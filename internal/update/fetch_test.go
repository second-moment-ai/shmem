package update

import (
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/telemetry"
)

// unroutable refuses connections at once, so a source pointed at it
// fails fast without touching the network.
const unroutable = "http://127.0.0.1:1/unroutable"

// withSources points both latest-version sources at the given URLs for
// one test, restoring TestMain's unroutable defaults afterwards.
// The first-party source is left unroutable; withFirstParty sets it.
func withSources(t *testing.T, redirectURL, apiURL string) {
	t.Helper()
	oldLatest, oldAPI := releasesLatestURL, releasesAPIURL
	releasesLatestURL, releasesAPIURL = redirectURL, apiURL
	t.Cleanup(func() { releasesLatestURL, releasesAPIURL = oldLatest, oldAPI })
}

func withFirstParty(t *testing.T, url string) {
	t.Helper()
	old := latestURL
	latestURL = url
	t.Setenv("SHMEM_UPDATE_CHECK_URL", "")
	t.Cleanup(func() { latestURL = old })
}

// firstPartyServer answers like GET /v1/latest, recording the
// User-Agent of each request.
func firstPartyServer(t *testing.T, status int, body string) (*httptest.Server, *[]string) {
	t.Helper()
	var agents []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		agents = append(agents, r.UserAgent())
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv, &agents
}

func TestFetchLatestPrefersFirstParty(t *testing.T) {
	fp, agents := firstPartyServer(t, http.StatusOK, `{"latest":"v2.0.0"}`)
	withFirstParty(t, fp.URL)
	rs := redirectServer(t, "v1.2.3")
	api, hits := apiServer(t, http.StatusOK, `{"tag_name":"v9.9.9"}`)
	withSources(t, rs.URL+"/o/r/releases/latest", api.URL)

	got, err := FetchLatestVersion()
	if err != nil || got != "v2.0.0" {
		t.Fatalf("got %q, %v; want v2.0.0 from shmem's own host", got, err)
	}
	if *hits != 0 {
		t.Errorf("API was called %d times; the first-party source answered", *hits)
	}
	if len(*agents) != 1 {
		t.Fatalf("first-party hits = %d, want 1", len(*agents))
	}
	if !regexp.MustCompile(`^shmem/\S+ \([a-z0-9]+/[a-z0-9]+\)$`).MatchString((*agents)[0]) {
		t.Errorf("User-Agent %q, want shmem/<version> (<os>/<arch>)", (*agents)[0])
	}
}

func TestFetchLatestFirstPartyFallsBackToGitHub(t *testing.T) {
	for name, fp := range map[string]struct {
		status int
		body   string
	}{
		"unavailable":   {http.StatusServiceUnavailable, ""},
		"not found":     {http.StatusNotFound, "404 page not found"},
		"empty latest":  {http.StatusOK, `{}`},
		"not json":      {http.StatusOK, "<html></html>"},
		"junk version":  {http.StatusOK, `{"latest":"../../etc"}`},
		"not a version": {http.StatusOK, `{"latest":"latest"}`},
		"a date":        {http.StatusOK, `{"latest":"2026-12-08"}`},
		"control chars": {http.StatusOK, `{"latest":"1.2.3\u001b[2J"}`},
	} {
		t.Run(name, func(t *testing.T) {
			srv, _ := firstPartyServer(t, fp.status, fp.body)
			withFirstParty(t, srv.URL)
			withSources(t, redirectServer(t, "v1.2.3").URL+"/o/r/releases/latest", unroutable)
			got, err := FetchLatestVersion()
			if err != nil || got != "v1.2.3" {
				t.Fatalf("got %q, %v; want v1.2.3 from GitHub", got, err)
			}
		})
	}
}

// Right after a release the server's cache can still hold the old tag
// for up to an hour; an explicit lookup must see GitHub's newer one.
func TestFetchLatestTakesNewerOfBoth(t *testing.T) {
	fp, _ := firstPartyServer(t, http.StatusOK, `{"latest":"v1.2.3"}`)
	withFirstParty(t, fp.URL)
	withSources(t, redirectServer(t, "v1.3.0").URL+"/o/r/releases/latest", unroutable)

	got, err := FetchLatestVersion()
	if err != nil || got != "v1.3.0" {
		t.Fatalf("got %q, %v; want v1.3.0, the newer answer", got, err)
	}
}

// A first-party host that hangs, rather than refusing, must not hold up
// GitHub's answer: short-lived processes exit long before httpTimeout.
func TestFetchLatestHangingFirstPartyDoesNotStarveGitHub(t *testing.T) {
	release := make(chan struct{})
	hang := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		<-release
	}))
	t.Cleanup(func() { close(release); hang.Close() })
	withFirstParty(t, hang.URL)
	withSources(t, redirectServer(t, "v1.2.3").URL+"/o/r/releases/latest", unroutable)

	got := make(chan string, 2)
	go func() { _ = fetchLatestEach(func(tag string) { got <- tag }, nil) }()
	select {
	case tag := <-got:
		if tag != "v1.2.3" {
			t.Errorf("first answer %q, want v1.2.3 from GitHub", tag)
		}
	case <-time.After(time.Second):
		t.Fatal("no answer within 1s while the first-party host hangs")
	}
}

func TestFetchLatestHonorsCheckURLOverride(t *testing.T) {
	withFirstParty(t, unroutable)
	srv, _ := firstPartyServer(t, http.StatusOK, `{"latest":"0.5.0"}`)
	t.Setenv("SHMEM_UPDATE_CHECK_URL", srv.URL)
	withSources(t, unroutable, unroutable)

	got, err := FetchLatestVersion()
	if err != nil || got != "v0.5.0" {
		t.Fatalf("got %q, %v; want v0.5.0 from the override", got, err)
	}
}

// The server behind /v1/latest uses FetchLatestFromGitHub; it must never
// ask the first-party source, which would be asking itself.
func TestFetchLatestFromGitHubSkipsFirstParty(t *testing.T) {
	fp, agents := firstPartyServer(t, http.StatusOK, `{"latest":"v2.0.0"}`)
	withFirstParty(t, fp.URL)
	withSources(t, redirectServer(t, "v1.2.3").URL+"/o/r/releases/latest", unroutable)

	got, err := FetchLatestFromGitHub()
	if err != nil || got != "v1.2.3" {
		t.Fatalf("got %q, %v; want v1.2.3", got, err)
	}
	if len(*agents) != 0 {
		t.Errorf("first-party source was asked %d times", len(*agents))
	}
}

func TestUserAgent(t *testing.T) {
	old := telemetry.Version
	t.Cleanup(func() { telemetry.Version = old })

	telemetry.Version = "v0.3.47 (abc123)"
	if ua := userAgent(); !strings.HasPrefix(ua, "shmem/v0.3.47 (") {
		t.Errorf("userAgent() = %q, want the trimmed version", ua)
	}
	telemetry.Version = ""
	if ua := userAgent(); !strings.HasPrefix(ua, "shmem/unknown (") {
		t.Errorf("userAgent() = %q, want shmem/unknown", ua)
	}
}

// redirectServer answers like github.com's releases/latest: a 302 to the
// tag page, which it also serves, so a client that followed the redirect
// would still get a 200 and fail the test's expectations loudly.
func redirectServer(t *testing.T, tag string) *httptest.Server {
	t.Helper()
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/releases/latest") {
			http.Redirect(w, r, srv.URL+"/o/r/releases/tag/"+tag, http.StatusFound)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func apiServer(t *testing.T, status int, body string) (*httptest.Server, *int) {
	t.Helper()
	hits := new(int)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		*hits++
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv, hits
}

func TestFetchLatestPrefersRedirect(t *testing.T) {
	rs := redirectServer(t, "v1.2.3")
	api, hits := apiServer(t, http.StatusOK, `{"tag_name":"v9.9.9"}`)
	withSources(t, rs.URL+"/o/r/releases/latest", api.URL)

	got, err := FetchLatestVersion()
	if err != nil {
		t.Fatalf("FetchLatestVersion: %v", err)
	}
	if got != "v1.2.3" {
		t.Errorf("got %q, want v1.2.3 from the redirect", got)
	}
	if *hits != 0 {
		t.Errorf("API was called %d times; the redirect answered, so it should not be", *hits)
	}
}

// The case this exists for: GitHub's per-IP API quota is spent (403),
// but the redirect still answers.
func TestFetchLatestRedirectWorksWhenAPIRateLimited(t *testing.T) {
	rs := redirectServer(t, "v0.3.42")
	api, _ := apiServer(t, http.StatusForbidden, `{"message":"API rate limit exceeded"}`)
	withSources(t, rs.URL+"/o/r/releases/latest", api.URL)

	got, err := FetchLatestVersion()
	if err != nil || got != "v0.3.42" {
		t.Fatalf("got %q, %v; want v0.3.42", got, err)
	}
}

func TestFetchLatestFallsBackToAPI(t *testing.T) {
	// A 200 instead of a redirect: the page's shape changed.
	notRedirect, _ := apiServer(t, http.StatusOK, "<html></html>")
	api, hits := apiServer(t, http.StatusOK, `{"tag_name":"0.4.0"}`)
	withSources(t, notRedirect.URL, api.URL)

	got, err := FetchLatestVersion()
	if err != nil || got != "v0.4.0" {
		t.Fatalf("got %q, %v; want v0.4.0 from the API", got, err)
	}
	if *hits != 1 {
		t.Errorf("API hits = %d, want 1", *hits)
	}
}

func TestFetchLatestBothFail(t *testing.T) {
	notRedirect, _ := apiServer(t, http.StatusNotFound, "")
	api, _ := apiServer(t, http.StatusForbidden, "")
	withSources(t, notRedirect.URL, api.URL)

	_, err := FetchLatestVersion()
	if err == nil {
		t.Fatal("want an error when both sources fail")
	}
	for _, want := range []string{"latest from shmem", "releases/latest", "HTTP 404", "releases API", "HTTP 403"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %q", err, want)
		}
	}
}

func TestParseLatestRedirect(t *testing.T) {
	cases := []struct {
		in, want string
		wantErr  bool
	}{
		{"https://github.com/second-moment-ai/homebrew-tap/releases/tag/v0.3.42", "v0.3.42", false},
		{"https://github.com/o/r/releases/tag/0.3.42", "v0.3.42", false},
		{"https://github.com/o/r/releases/tag/v1.0.0?x=1", "v1.0.0", false},
		{"/o/r/releases/tag/v2.0.0", "v2.0.0", false},
		// A repo with no releases redirects to the releases list.
		{"https://github.com/o/r/releases", "", true},
		{"https://github.com/o/r/releases/tag/", "", true},
		{"", "", true},
	}
	for _, c := range cases {
		got, err := parseLatestRedirect(c.in)
		if (err != nil) != c.wantErr || got != c.want {
			t.Errorf("parseLatestRedirect(%q) = %q, %v; want %q, err=%v", c.in, got, err, c.want, c.wantErr)
		}
	}
}
