package mcpserver

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

const appOrigin = "https://app.example.com"

// cors sends one request with an Origin and returns the response.
func cors(t *testing.T, method, url, origin string, header map[string]string) *http.Response {
	t.Helper()
	req, _ := http.NewRequest(method, url, nil)
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	for k, v := range header {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp
}

// A web app on an allowed origin can call the API from a browser: its
// preflight is answered before authentication, and every answer, errors
// included, is readable by it. Any other origin gets no CORS headers.
func TestAPICORS(t *testing.T) {
	t.Setenv(AllowedOriginsEnv, appOrigin+":443, https://other-app.example.com/, https://*.example.com")
	w := newFactAPIWorld(t)
	fact := w.srv + "/v1/facts/" + w.shared
	bob := map[string]string{"Authorization": "Bearer bob-token"}

	pre := cors(t, http.MethodOptions, fact, appOrigin, map[string]string{
		"Access-Control-Request-Method":  "GET",
		"Access-Control-Request-Headers": "authorization",
	})
	if pre.StatusCode != http.StatusNoContent || pre.Header.Get("Access-Control-Allow-Origin") != appOrigin ||
		!strings.Contains(pre.Header.Get("Access-Control-Allow-Headers"), "Authorization") ||
		pre.Header.Get("Access-Control-Max-Age") == "" {
		t.Errorf("preflight: %d %v", pre.StatusCode, pre.Header)
	}
	if pre.Header.Get("Access-Control-Allow-Credentials") != "" {
		t.Error("preflight allows credentials; the API takes no cookies")
	}
	// Every method a route uses, PATCH (projects.rename) included.
	for _, m := range []string{"GET", "POST", "PUT", "PATCH", "DELETE"} {
		if !strings.Contains(pre.Header.Get("Access-Control-Allow-Methods"), m) {
			t.Errorf("preflight methods %q lack %s", pre.Header.Get("Access-Control-Allow-Methods"), m)
		}
	}

	for name, c := range map[string]struct {
		header map[string]string
		code   int
	}{
		"fact by bearer":   {bob, http.StatusOK},
		"without a token":  {nil, http.StatusUnauthorized},
		"a fact not found": {bob, http.StatusNotFound},
	} {
		url := fact
		if name == "a fact not found" {
			url = w.srv + "/v1/facts/" + w.kept
		}
		resp := cors(t, http.MethodGet, url, appOrigin, c.header)
		if resp.StatusCode != c.code || resp.Header.Get("Access-Control-Allow-Origin") != appOrigin ||
			!strings.Contains(resp.Header.Get("Access-Control-Expose-Headers"), "WWW-Authenticate") {
			t.Errorf("%s: %d, %v", name, resp.StatusCode, resp.Header)
		}
	}
	if resp := cors(t, http.MethodGet, fact, "https://other-app.example.com", bob); resp.Header.Get("Access-Control-Allow-Origin") != "https://other-app.example.com" {
		t.Errorf("second allowed origin: %v", resp.Header)
	}

	for _, origin := range []string{"https://evil.example", "https://app.example.com.evil.example", "https://x.example.com", ""} {
		if resp := cors(t, http.MethodGet, fact, origin, bob); resp.Header.Get("Access-Control-Allow-Origin") != "" {
			t.Errorf("origin %q got allow-origin %q", origin, resp.Header.Get("Access-Control-Allow-Origin"))
		}
		pre := cors(t, http.MethodOptions, fact, origin, map[string]string{"Access-Control-Request-Method": "GET"})
		if pre.Header.Get("Access-Control-Allow-Origin") != "" || pre.StatusCode == http.StatusNoContent {
			t.Errorf("preflight from %q: %d %v", origin, pre.StatusCode, pre.Header)
		}
	}
}

// With no allowed origins, the API sends no CORS headers at all.
func TestAPINoCORSByDefault(t *testing.T) {
	t.Setenv(AllowedOriginsEnv, "")
	w := newFactAPIWorld(t)
	resp := cors(t, http.MethodGet, w.srv+"/v1/facts/"+w.shared, appOrigin, map[string]string{"Authorization": "Bearer bob-token"})
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Access-Control-Allow-Origin") != "" {
		t.Errorf("%d %v", resp.StatusCode, resp.Header)
	}
}

// With SHMEM_PERMALINK_BASE, links name the web app, and the server no
// longer answers /f/<id> itself. A malformed base is ignored.
func TestPermalinkBase(t *testing.T) {
	t.Setenv(PermalinkBaseEnv, appOrigin+"/")
	w := newFactAPIWorld(t)

	var view FactView
	if _, err := w.alice.CallToolStructured(context.Background(), "share_show", map[string]any{"fact_id": w.shared}, &view); err != nil {
		t.Fatal(err)
	}
	link := appOrigin + "/f/" + w.shared
	if len(view.Permalinks) != 1 || view.Permalinks[0].URL != link {
		t.Fatalf("permalinks = %+v, want %s", view.Permalinks, link)
	}
	// A teammate pastes the app's link in place of the id.
	var theirs FactView
	if err := json.Unmarshal([]byte(call(t, w.bob, "share_show", map[string]any{"fact_id": link})), &theirs); err != nil || theirs.ID != w.shared {
		t.Errorf("bob's view by the app's link: %+v %v", theirs, err)
	}

	for name, header := range map[string]map[string]string{
		"browser": {"Accept": "text/html"},
		"bearer":  {"Authorization": "Bearer bob-token"},
		"json":    {"Accept": "application/json"},
	} {
		if resp := cors(t, http.MethodGet, w.srv+"/f/"+w.shared, "", header); resp.StatusCode != http.StatusNotFound {
			t.Errorf("%s on the server's /f/: %d, want 404", name, resp.StatusCode)
		}
	}

	for _, bad := range []string{"app.example.com", "https://app.example.com/path", "ftp://app.example.com", "https://user@app.example.com"} {
		t.Setenv(PermalinkBaseEnv, bad)
		if base := permalinkBase(); base != "https://shmem.example.com" {
			t.Errorf("base %q: links point at %q, want the server", bad, base)
		}
	}
}
