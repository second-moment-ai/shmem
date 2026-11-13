package mcpserver

import (
	"testing"

	"github.com/second-moment-ai/shmem/internal/types"
)

// Recall names whose memory a fact is when it isn't the caller's, so a
// teammate's "the user ..." doesn't read as the caller.
func TestRecallLabelsOthersFacts(t *testing.T) {
	alice := types.Fact{Source: "user", OwnerUser: "alice@example.com"}
	bob := types.Fact{Source: "llm", OwnerUser: "bob@example.com"}
	legacy := types.Fact{Source: "user", CallerUser: "bob@laptop"}
	unowned := types.Fact{Source: "user"}

	hosted := othersLabel(RequestScope{User: "bob@example.com"}, nil, nil)
	for f, want := range map[*types.Fact]string{
		&alice:   "user, from alice@example.com",
		&bob:     "llm",
		&unowned: "user",
	} {
		if got := hosted(*f); got != want {
			t.Errorf("hosted label for %+v = %q, want %q", *f, got, want)
		}
	}

	// Locally the caller is the author stamp or the cached account.
	t.Setenv("SHMEM_ROOT", t.TempDir())
	t.Setenv("SHMEM_CALLER_USER", "bob@laptop")
	local := othersLabel(RequestScope{}, nil, nil)
	if got := local(legacy); got != "user" {
		t.Errorf("own device-stamped fact labeled %q", got)
	}
	if got := local(alice); got != "user, from alice@example.com" {
		t.Errorf("teammate's fact labeled %q", got)
	}

	// No caller identity: nothing to tell apart, so no labels.
	t.Setenv("SHMEM_CALLER_USER", "")
	if got := othersLabel(RequestScope{}, nil, nil)(alice); got != "user" {
		t.Errorf("label with no caller identity = %q", got)
	}
}

// With a display name known, recall names the person rather than
// printing their account.
func TestRecallLabelsUseDisplayNames(t *testing.T) {
	names := func(a string) string {
		if a == "u_8271@acme.embedded.example" {
			return "Dana Ruiz"
		}
		return ""
	}
	dana := types.Fact{Source: "user", OwnerUser: "u_8271@acme.embedded.example"}
	carol := types.Fact{Source: "user", OwnerUser: "carol@example.com"}
	label := othersLabel(RequestScope{User: "bob@example.com"}, names, []types.Fact{dana, carol})
	if got := label(dana); got != "user, from Dana Ruiz" {
		t.Errorf("named teammate labeled %q", got)
	}
	if got := label(carol); got != "user, from carol@example.com" {
		t.Errorf("unnamed teammate labeled %q", got)
	}
}

// A name is chosen by its owner, so recall adds the account whenever a
// name could pass for someone else: a namesake in the results, the
// caller's own name, or another person's account.
func TestRecallLabelsKeepNamesakesApart(t *testing.T) {
	names := map[string]string{
		"bob@example.com": "Bob Ito",
		"u_2@app.example": "Evan Ito",
		"u_3@app.example": "Evan Ito",
		"u_4@app.example": "Bob Ito",
		"u_5@app.example": "carol@example.com",
	}
	var facts []types.Fact
	for _, a := range []string{"u_2@app.example", "u_3@app.example", "u_4@app.example", "u_5@app.example", "carol@example.com"} {
		facts = append(facts, types.Fact{Source: "user", OwnerUser: a})
	}
	label := othersLabel(RequestScope{User: "bob@example.com"}, func(a string) string { return names[a] }, facts)
	for i, want := range []string{
		"user, from Evan Ito <u_2@app.example>",
		"user, from Evan Ito <u_3@app.example>",
		"user, from Bob Ito <u_4@app.example>",
		"user, from carol@example.com <u_5@app.example>",
		"user, from carol@example.com",
	} {
		if got := label(facts[i]); got != want {
			t.Errorf("label(%s) = %q, want %q", facts[i].OwnerUser, got, want)
		}
	}
}
