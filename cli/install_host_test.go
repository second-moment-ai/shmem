package cli

import (
	"io/fs"
	"strings"
	"testing"

	"github.com/second-moment-ai/shmem/docs"
)

// Three sources disagreed about which hosts `install --for` supports:
// install.md advertised eight, normalizeHost accepted four, and the
// dispatch switch handled three. `--for opencode` therefore normalized
// cleanly and then failed in the switch, even though
// runInitOpenCodeGlobal existed and `init --for opencode` used it.
//
// These lock the three lists together.

// Every host normalizeHost accepts must be one install can actually wire.
// If someone adds a host to normalizeHost without wiring the dispatch,
// this catches it before a user does.
func TestNormalizeHost_AcceptsExactlyTheAutoInstallableSet(t *testing.T) {
	for _, h := range autoInstallableHosts {
		got, err := normalizeHost(h)
		if err != nil {
			t.Errorf("normalizeHost(%q) rejected an auto-installable host: %v", h, err)
			continue
		}
		if got != h {
			t.Errorf("normalizeHost(%q) = %q; the canonical name must match the dispatch case", h, got)
		}
	}
}

// The aliases users actually type must reach the same canonical names.
func TestNormalizeHost_Aliases(t *testing.T) {
	for in, want := range map[string]string{
		"claude":    "claude-code",
		"codex":     "codex-cli",
		"copilot":   "copilot-cli",
		"gemini":    "gemini-cli",
		"open-code": "opencode",
		"":          "claude-code",
	} {
		got, err := normalizeHost(in)
		if err != nil {
			t.Errorf("normalizeHost(%q): unexpected error %v", in, err)
			continue
		}
		if got != want {
			t.Errorf("normalizeHost(%q) = %q, want %q", in, got, want)
		}
	}
}

// A host we recognize but can't automate should route the caller to the
// manual steps. The agent-install guide is written for agents doing setup
// unattended, so a bare "unknown host" leaves them with nothing to act on
// and no way to tell a broken shmem from a wrong doc.
func TestUnsupportedHostErr_RoutesManualHostsToTheirDocs(t *testing.T) {
	for _, h := range []string{"nanoclaw", "openclaw", "cursor", "cowork"} {
		err := unsupportedHostErr(h)
		if err == nil {
			t.Fatalf("unsupportedHostErr(%q) returned nil", h)
		}
		msg := err.Error()
		if !strings.Contains(msg, "manual wiring") {
			t.Errorf("%s: should say it needs manual wiring, got %q", h, msg)
		}
		if !strings.Contains(msg, "docs/install/#") {
			t.Errorf("%s: should link a docs anchor, got %q", h, msg)
		}
	}
}

// The docs anchors are hand-written strings pointing into generated HTML,
// so they rot silently — a renamed heading turns the one actionable part
// of the error into a dead link. My first attempt at the nanoclaw anchor
// was already wrong (" / " renders as "--", not "-"). Check them against
// the real embedded site.
func TestManualHostAnchorsExistInGeneratedDocs(t *testing.T) {
	site, err := docs.FS()
	if err != nil {
		t.Fatalf("embedded docs: %v", err)
	}
	page, err := fs.ReadFile(site, "install/index.html")
	if err != nil {
		t.Skipf("install page not in embedded docs (run `make docs`): %v", err)
	}
	html := string(page)
	for host, anchor := range manualHosts {
		if !strings.Contains(html, `id="`+anchor+`"`) {
			t.Errorf("manualHosts[%q] points at #%s, which no heading in install/index.html defines",
				host, anchor)
		}
	}
}

// Case and stray whitespace shouldn't drop a user onto the generic path.
func TestUnsupportedHostErr_ManualHostsAreCaseInsensitive(t *testing.T) {
	if msg := unsupportedHostErr("  NanoClaw ").Error(); !strings.Contains(msg, "manual wiring") {
		t.Errorf("expected manual-wiring routing for a messy spelling, got %q", msg)
	}
}

// A genuinely unknown host still lists the real supported set — and that
// list is generated, so it can't drift from the dispatch again.
func TestUnsupportedHostErr_UnknownHostListsSupported(t *testing.T) {
	msg := unsupportedHostErr("emacs").Error()
	if strings.Contains(msg, "manual wiring") {
		t.Errorf("an unknown host should not claim documented manual steps: %q", msg)
	}
	for _, h := range autoInstallableHosts {
		if !strings.Contains(msg, h) {
			t.Errorf("supported list is missing %q: %q", h, msg)
		}
	}
}
