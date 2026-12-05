package update

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// withSources points both latest-version sources at the given URLs for
// one test, restoring TestMain's unroutable defaults afterwards.
func withSources(t *testing.T, latestURL, apiURL string) {
	t.Helper()
	oldLatest, oldAPI := releasesLatestURL, releasesAPIURL
	releasesLatestURL, releasesAPIURL = latestURL, apiURL
	t.Cleanup(func() { releasesLatestURL, releasesAPIURL = oldLatest, oldAPI })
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
	for _, want := range []string{"releases/latest", "HTTP 404", "releases API", "HTTP 403"} {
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
