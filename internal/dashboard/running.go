package dashboard

import (
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/second-moment-ai/shmem/internal/projects"
)

// runningFile records the URL of the dashboard serving this root, so other
// commands (shmem ask) can link to it. It names a dashboard that may have
// stopped since, so readers check that it answers before using it.
const runningFile = "dashboard.json"

type runningInfo struct {
	URL string `json:"url"`
	PID int    `json:"pid"`
}

func runningPath() string {
	return filepath.Join(projects.GetShmemRoot(), runningFile)
}

// RecordRunning notes that a dashboard for this root is serving at base
// ("http://127.0.0.1:8706"). The returned function removes the note, if
// it is still this process's.
func RecordRunning(base string) func() {
	path := runningPath()
	data, _ := json.Marshal(runningInfo{URL: base, PID: os.Getpid()})
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return func() {}
	}
	return func() {
		if info, ok := readRunning(path); ok && info.PID == os.Getpid() {
			_ = os.Remove(path)
		}
	}
}

func readRunning(path string) (runningInfo, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return runningInfo{}, false
	}
	var info runningInfo
	if json.Unmarshal(data, &info) != nil || info.URL == "" {
		return runningInfo{}, false
	}
	return info, true
}

// runningProbeTimeout bounds the check that a recorded dashboard is up. It
// is a loopback request, so anything slower means it isn't.
const runningProbeTimeout = 300 * time.Millisecond

// RunningURL returns the base URL of the dashboard serving this root, or ""
// when none was started or it no longer answers.
func RunningURL() string {
	info, ok := readRunning(runningPath())
	if !ok {
		return ""
	}
	u, err := url.Parse(info.URL)
	if err != nil || (u.Hostname() != "127.0.0.1" && u.Hostname() != "localhost") {
		return ""
	}
	// Probe without the token: the note can outlive the dashboard (a
	// Ctrl-C skips its cleanup), and whoever holds the port now must not
	// be handed a secret. A dashboard answers the API with 401 when not
	// signed in; anything else isn't one.
	client := http.Client{Timeout: runningProbeTimeout}
	resp, err := client.Get(strings.TrimRight(info.URL, "/") + "/api/config")
	if err != nil {
		return ""
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized && resp.StatusCode != http.StatusOK {
		return ""
	}
	return info.URL
}

// FactURL is a fact's permalink on the dashboard at base: the page that
// opens that fact on its own.
func FactURL(base, id string) string {
	return strings.TrimRight(base, "/") + "/#/fact/" + url.PathEscape(id)
}
