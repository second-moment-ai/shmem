package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/login"
	"github.com/second-moment-ai/shmem/internal/remotes"
	"github.com/second-moment-ai/shmem/internal/sqlitedrv"
)

// runCLI runs `shmem <args>` in a child process (the test binary, via
// cliArgsEnv) with the test's environment, and returns its stdout,
// stderr, and exit code.
func runCLI(t *testing.T, args ...string) (stdout, stderr string, code int) {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(),
		cliArgsEnv+"="+string(raw),
		"SHMEM_TELEMETRY=off",
		"SHMEM_NO_UPDATE_CHECK=1",
		// The child is this test binary too, and starts with the root
		// this test set up: let it open the store there.
		sqlitedrv.TestInheritEnv+"=1",
	)
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	err = cmd.Run()
	var exit *exec.ExitError
	switch {
	case err == nil:
	case errors.As(err, &exit):
		code = exit.ExitCode()
	default:
		t.Fatalf("run %v: %v", args, err)
	}
	return out.String(), errOut.String(), code
}

// refusingServer answers every request 401, as a server does once it
// no longer accepts this machine's token.
func refusingServer(t *testing.T) string {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "invalid token", http.StatusUnauthorized)
	}))
	t.Cleanup(ts.Close)
	return ts.URL
}

// A remote that refuses the token must not read as "nothing to sync":
// push and pull say the machine is signed out, point at `shmem login`,
// and exit non-zero. Before, `pull` printed "Pulled: cursor already
// current." and `push` "Pushed: sent=0 failed=0 skipped=0", both exit 0.
func TestPushPull_RemoteRefusesToken(t *testing.T) {
	url := refusingServer(t)
	configureRemote(t, url)
	seedLocal(t, 2).Close() // push --all needs facts to send

	for _, args := range [][]string{
		{"pull"},
		{"pull", "--all"},
		{"pull", "--project", "bob/notes"},
		{"push"},
		{"push", "--all"},
		{"admin", "queue", "--flush"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			stdout, stderr, code := runCLI(t, args...)
			if code != 1 {
				t.Errorf("exit code = %d, want 1\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
			}
			for _, want := range []string{"signed out of " + login.HostOf(url), "no longer accepts", "shmem login"} {
				if !strings.Contains(stderr, want) {
					t.Errorf("stderr missing %q:\n%s", want, stderr)
				}
			}
			for _, bad := range []string{"cursor already current", "Pushed:", "Flush:", "unreachable"} {
				if strings.Contains(stdout, bad) {
					t.Errorf("stdout reports %q despite the refusal:\n%s", bad, stdout)
				}
			}
		})
	}
}

// Read commands still answer from local data, but say why sync stopped
// rather than staying silent.
func TestRead_RemoteRefusesToken_Warns(t *testing.T) {
	configureRemote(t, refusingServer(t))
	seedLocal(t, 1).Close()

	stdout, stderr, code := runCLI(t, "query", "local")
	if code != 0 {
		t.Fatalf("query exit code = %d, want 0 (reads fall back to local)\nstderr:\n%s", code, stderr)
	}
	if !strings.Contains(stdout, "local fact") {
		t.Errorf("query should still answer from local data:\n%s", stdout)
	}
	url := defaultRemoteURL()
	want := remotes.SignedOutLine(url, true)
	if !strings.Contains(stderr, want) {
		t.Errorf("query should say this machine is signed out (%q):\n%s", want, stderr)
	}
	// The signed-out line names the test server, whose port can itself
	// hold "401" (127.0.0.1:40145): look for the status outside it.
	rest := strings.ReplaceAll(stderr, want, "")
	if strings.Contains(rest, "401") || strings.Contains(stderr, "sync pull failed") {
		t.Errorf("query should not print the raw refusal:\n%s", stderr)
	}
}

// A write still lands locally and queues, but says sync has stopped.
func TestWrite_RemoteRefusesToken_Warns(t *testing.T) {
	configureRemote(t, refusingServer(t))
	seedLocal(t, 1).Close()

	_, stderr, code := runCLI(t, "add", "a note written while signed out")
	if code != 0 {
		t.Fatalf("add exit code = %d, want 0 (writes queue locally)\nstderr:\n%s", code, stderr)
	}
	if want := remotes.SignedOutLine(defaultRemoteURL(), false); strings.Count(stderr, want) != 1 {
		t.Errorf("add should warn that the remote refused the token:\n%s", stderr)
	}
}

// A signed-in remote whose session has ended never sends a request, so
// no 401 comes back; it is still a refusal, not an offline remote.
func TestPushPull_SessionEnded(t *testing.T) {
	_, url := stubPullServer(t, nil, 10, 10) // would accept any token
	t.Setenv("SHMEM_ROOT", t.TempDir())
	if err := remotes.Put(remotes.Remote{
		Name:  "origin",
		URL:   url,
		Token: "expired-access-token",
		Session: &remotes.Session{
			TokenURL: url + "/token",
			ClientID: "client",
			Expiry:   time.Now().Add(-time.Hour), // RefreshToken empty: signed out
		},
	}); err != nil {
		t.Fatal(err)
	}
	seedLocal(t, 1).Close()

	for _, args := range [][]string{{"pull"}, {"push"}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			stdout, stderr, code := runCLI(t, args...)
			if code != 1 {
				t.Errorf("exit code = %d, want 1\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
			}
			if want := "signed out of " + login.HostOf(url) + ": run `shmem login`"; !strings.Contains(stderr, want) {
				t.Errorf("stderr missing %q:\n%s", want, stderr)
			}
			if strings.Contains(stdout, "cursor already current") || strings.Contains(stdout, "Pushed:") {
				t.Errorf("stdout reports success despite the ended session:\n%s", stdout)
			}
		})
	}
}
