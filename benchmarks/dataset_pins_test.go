package benchmarks

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// The corpus digests live in two places that cannot import each other:
// scripts/fetch-datasets.sh verifies downloads, and upstreamCorpora here
// decides whether a loaded corpus is recognized. If they drift, the failure is
// quiet and bad in both directions — the script happily installs a corpus the
// harness then calls unrecognized, or the harness blesses bytes the script
// would have rejected.
//
// This test needs no network and no dataset, so it runs on every push. The
// network half is `scripts/fetch-datasets.sh --check`, which CI runs on a
// schedule and whenever the script changes.

func readFetchScript(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile("../scripts/fetch-datasets.sh")
	if err != nil {
		t.Fatalf("read fetch-datasets.sh: %v", err)
	}
	return string(data)
}

func shellVar(t *testing.T, script, name string) string {
	t.Helper()
	re := regexp.MustCompile(`(?m)^` + regexp.QuoteMeta(name) + `=(\S+)`)
	m := re.FindStringSubmatch(script)
	if m == nil {
		t.Fatalf("fetch-datasets.sh no longer defines %s — if it was renamed, update this test", name)
	}
	return m[1]
}

func TestFetchScriptPinsMatchHarness(t *testing.T) {
	script := readFetchScript(t)

	for _, tc := range []struct {
		shellVar string
		want     string // the name upstreamCorpora gives this digest
	}{
		{"ORACLE_SHA", "longmemeval_oracle"},
		{"S_SHA", "longmemeval_s_cleaned"},
	} {
		digest := shellVar(t, script, tc.shellVar)
		name, ok := upstreamCorpora[digest]
		if !ok {
			t.Errorf("fetch-datasets.sh pins %s=%s, which upstreamCorpora does not recognize.\n"+
				"The script would install a corpus this harness then reports as matching no "+
				"published upstream.", tc.shellVar, digest)
			continue
		}
		if name != tc.want {
			t.Errorf("%s=%s maps to %q, want %q", tc.shellVar, digest, name, tc.want)
		}
	}
}

// A digest cannot be both current and retired, and a retired one must never be
// what the fetch script installs.
func TestRetiredCorporaAreNotPinnedForDownload(t *testing.T) {
	script := readFetchScript(t)

	for digest, name := range supersededCorpora {
		if _, alsoCurrent := upstreamCorpora[digest]; alsoCurrent {
			t.Errorf("%s (%s) is listed as both current and superseded", digest, name)
		}
		if strings.Contains(script, digest) {
			t.Errorf("fetch-datasets.sh pins %s, which is %s.\n"+
				"Downloading a retired corpus is the failure this pin exists to prevent.",
				digest, name)
		}
	}
}

// The script writes the corpora under specific names; the loader looks for
// those names when LONGMEMEVAL_PATH is unset. If they disagree, a correct
// fetch is followed by a skipped benchmark, which reads as "no dataset" rather
// than "wrong filename".
func TestFetchedFilenamesAreWhatTheLoaderLooksFor(t *testing.T) {
	script := readFetchScript(t)

	for _, name := range []string{"longmemeval_oracle.json", "longmemeval_s_cleaned.json"} {
		if !strings.Contains(script, name) {
			t.Errorf("fetch-datasets.sh does not mention %s, but the loader looks for it", name)
		}
		if !strings.Contains(defaultCorpusCandidates(), name) {
			t.Errorf("loader does not look for %s, but fetch-datasets.sh installs it", name)
		}
	}
}
