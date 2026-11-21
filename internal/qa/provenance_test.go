package qa

import (
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/types"
)

func TestOwnershipForeign(t *testing.T) {
	names := func(a string) string {
		if a == "priya@example.com" {
			return "priya"
		}
		return ""
	}
	cases := []struct {
		name       string
		owner, via string
		trustOwner bool
		want       bool
	}{
		{"teammate replica, swept", "priya@example.com", "sweep", false, true},
		{"teammate replica, pushed", "priya@example.com", "wire", false, true},
		{"own fact swept back", "me@example.com", "sweep", false, false},
		{"teammate's fact pulled into the own root", "priya@example.com", "pull", false, true},
		{"own fact pulled from another machine", "me@example.com", "pull", false, false},
		{"local write, owner not trusted", "me@laptop", "", false, false},
		{"server: teammate's fact in a shared project", "priya@example.com", "", true, true},
		{"server: own fact", "me@example.com", "", true, false},
		{"server: no owner recorded", "", "", true, false},
	}
	for _, c := range cases {
		own := newOwnership([]string{"me@example.com"}, c.trustOwner)
		f := types.Fact{OwnerUser: c.owner, Metadata: map[string]string{}}
		if c.via != "" {
			f.Metadata["via"] = c.via
		}
		if got := own.foreign(f); got != c.want {
			t.Errorf("%s: foreign = %v, want %v", c.name, got, c.want)
		}
		if c.want && c.owner == "priya@example.com" {
			if got := own.name(f, names); got != "priya" {
				t.Errorf("%s: name = %q", c.name, got)
			}
		}
	}
}

func TestStampLine(t *testing.T) {
	cases := []struct {
		meta map[string]string
		want string
	}{
		{map[string]string{types.StampRepo: "github.com/acme/billing", types.StampBranch: "fix/retry-cap", types.StampHost: "laptop", types.StampAppProject: "Q4 pricing", types.StampDir: "~/src/billing", types.StampProjectSource: "marker"},
			"github.com/acme/billing (branch fix/retry-cap) · on laptop · app: Q4 pricing"},
		{map[string]string{types.StampDir: "~/notes", types.StampCloud: "codespaces"}, "~/notes · on codespaces"},
		{map[string]string{types.StampHost: "box", types.StampCloud: "claude-code-cloud"}, "on box (claude-code-cloud)"},
		{map[string]string{types.StampProjectSource: "fallback"}, ""},
		{nil, ""},
	}
	for _, c := range cases {
		if got := stampLine(types.Fact{Metadata: c.meta}); got != c.want {
			t.Errorf("stampLine(%v) = %q, want %q", c.meta, got, c.want)
		}
	}
}

// A conversational fact with stamps keeps conversation framing, and its
// stamps appear only as the stamp line.
func TestStampsDoNotChangeFraming(t *testing.T) {
	f := types.Fact{ID: "a", Content: "we picked JWT", Source: types.SourceUser, Timestamp: time.Date(2026, 3, 2, 14, 0, 0, 0, time.UTC),
		Metadata: map[string]string{types.StampRepo: "github.com/acme/api", types.StampProjectSource: "fallback"}}
	ctx := FormatContext([]types.Fact{f}, 0)
	if !strings.Contains(ctx, "--- Conversation at 14:00 ---") || strings.Contains(ctx, "stamp_") {
		t.Errorf("framing changed or stamps leaked into attribution:\n%s", ctx)
	}
	if !strings.Contains(ctx, "[14:00] · github.com/acme/api\nwe picked JWT") {
		t.Errorf("stamp line missing:\n%s", ctx)
	}
}

// A teammate's fact reaches the model without its owner's provenance, on
// both the local rule (replica marker) and the server rule (owner).
func TestAskStripsTeammateStamps(t *testing.T) {
	for _, tc := range []struct {
		name       string
		via        string
		trustOwner bool
	}{
		{"local replica", "sweep", false},
		{"server shared project", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			memDB, err := db.Open(t.TempDir(), llm.NewMockLLM(), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer memDB.Close()
			base := time.Date(2026, 9, 2, 14, 10, 0, 0, time.UTC)
			theirs := types.NewFact("billing retry cap is 3, set after the runner storm", types.SourceUser)
			theirs.Timestamp = base
			theirs.OwnerUser = "priya@example.com"
			theirs.CallerUser = "priya@example.com"
			theirs.Metadata = map[string]string{types.StampRepo: "github.com/acme/secret", types.StampDir: "~/private/x", types.StampHost: "priya-mbp"}
			if tc.via != "" {
				theirs.Metadata["via"] = tc.via
			}
			mine := types.NewFact("billing retry backoff base is 250ms", types.SourceUser)
			mine.Timestamp = base.Add(time.Hour)
			mine.OwnerUser = "me@example.com"
			mine.CallerUser = "me@example.com"
			mine.Metadata = map[string]string{types.StampRepo: "github.com/acme/billing", types.StampHost: "laptop"}
			for _, f := range []types.Fact{theirs, mine} {
				if err := memDB.Store.Add(f); err != nil {
					t.Fatal(err)
				}
			}

			cap := newCaptureLLM("Cap is 3 ⟦1⟧, backoff 250ms ⟦2⟧.")
			p, _ := NewPipeline(memDB, cap)
			res, err := p.Ask("what is the billing retry cap and backoff?", 10, nil, AskOptions{
				MaxFactsExplicit: true, Asker: []string{"me@example.com"}, TrustOwner: tc.trustOwner,
				Names: func(a string) string {
					if a == "priya@example.com" {
						return "Priya"
					}
					return ""
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			for _, leak := range []string{"github.com/acme/secret", "~/private/x", "priya-mbp"} {
				if strings.Contains(cap.lastPrompt, leak) {
					t.Errorf("teammate stamp %q reached the prompt:\n%s", leak, cap.lastPrompt)
				}
			}
			if !strings.Contains(cap.lastPrompt, "github.com/acme/billing · on laptop") {
				t.Errorf("own stamp line missing:\n%s", cap.lastPrompt)
			}
			if len(res.Citations) != 2 {
				t.Fatalf("citations = %+v", res.Citations)
			}
			byTitle := map[string]Citation{}
			for _, c := range res.Citations {
				byTitle[c.Title] = c
			}
			if c := byTitle["billing retry cap is 3, set after the runner storm"]; c.From != "Priya" || c.Repo != "" {
				t.Errorf("teammate citation = %+v, want from Priya and no repo", c)
			}
			if c := byTitle["billing retry backoff base is 250ms"]; c.From != "" || c.Repo != "github.com/acme/billing" {
				t.Errorf("own citation = %+v", c)
			}
		})
	}
}

// With an audience allowlist, a teammate's fact keeps only its audience
// keys; the asker's own fact keeps everything.
func TestFenceForeign(t *testing.T) {
	own := newOwnership([]string{"me@example.com"}, true)
	mine := types.Fact{ID: "m", OwnerUser: "me@example.com", Metadata: map[string]string{"session_id": "s", types.StampRepo: "r"}}
	theirs := types.Fact{ID: "t", OwnerUser: "priya@example.com", Metadata: map[string]string{"session_id": "s", "customer": "acme", "title": "T", types.StampRepo: "r"}}
	audience := func(m map[string]string) map[string]string {
		if v, ok := m["title"]; ok {
			return map[string]string{"title": v}
		}
		return nil
	}
	got := fenceForeign([]types.Fact{mine, theirs}, own, audience)
	if len(got[0].Metadata) != 2 {
		t.Errorf("own fact was fenced: %v", got[0].Metadata)
	}
	if len(got[1].Metadata) != 1 || got[1].Metadata["title"] != "T" {
		t.Errorf("teammate fact = %v, want only its title", got[1].Metadata)
	}
	if len(theirs.Metadata) != 4 {
		t.Error("the input fact was modified")
	}
	// The replica marker survives the allowlist: it is what makes a local
	// replica foreign, and ownership is checked again on the fenced fact.
	local := newOwnership([]string{"me@example.com"}, false)
	replica := types.Fact{ID: "r", OwnerUser: "priya@example.com", Metadata: map[string]string{"via": "sweep", "customer": "acme"}}
	got = fenceForeign([]types.Fact{replica}, local, audience)
	if got[0].Metadata["via"] != "sweep" || got[0].Metadata["customer"] != "" || !local.foreign(got[0]) {
		t.Errorf("fenced replica = %v, want its via kept and still foreign", got[0].Metadata)
	}
	// Without an allowlist only stamps go.
	got = fenceForeign([]types.Fact{theirs}, own, nil)
	if _, ok := got[0].Metadata[types.StampRepo]; ok || got[0].Metadata["customer"] != "acme" {
		t.Errorf("default fence = %v", got[0].Metadata)
	}
}
