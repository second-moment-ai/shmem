package qa

import (
	"strings"
	"testing"

	"github.com/second-moment-ai/shmem/internal/types"
)

// Tests for per-person labels in the synthesis context.
//
// The defect these cover: FormatContext stripped caller_user and never
// rendered owner_user, so on a store holding a teammate's replicated
// project every "user" line read as the asker. "What do you know about me?"
// answered with the teammate's quotes and working style.

func personFact(t *testing.T, at, owner, stamp, content string) types.Fact {
	t.Helper()
	return types.Fact{
		Content:    content,
		Source:     types.SourceUser,
		Timestamp:  ts(t, at),
		OwnerUser:  owner,
		CallerUser: stamp,
	}
}

// The regression guard: the asker's own single-author memory must format
// byte-identically to the unlabeled path, or this change rewrites the prompt
// for every solo user.
func TestFormatContextFor_AskerOnlyIsUnchanged(t *testing.T) {
	facts := []types.Fact{
		personFact(t, "2026/09/01 10:00", "dan@example.com", "dan@laptop", "shipping the wiki"),
		personFact(t, "2026/09/01 10:05", "dan@example.com", "dan@laptop", "decided on snapshots"),
	}
	got := FormatContextFor(facts, 0, []string{"dan@laptop", "dan@example.com"})
	if want := FormatContext(facts, 0); got != want {
		t.Errorf("asker-only set changed:\ngot:\n%s\nwant:\n%s", got, want)
	}
	if strings.Contains(got, "from ") {
		t.Errorf("asker-only set should carry no person labels:\n%s", got)
	}
}

// The benchmark corpus and pre-identity stores carry no identity at all.
func TestFormatContextFor_NoIdentityIsUnchanged(t *testing.T) {
	facts := []types.Fact{
		{Content: "I went to the gym", Source: types.SourceUser, Timestamp: ts(t, "2023/04/10 17:50")},
		{Content: "That's great!", Source: types.SourceLLM, Timestamp: ts(t, "2023/04/10 17:51")},
	}
	if got, want := FormatContextFor(facts, 0, []string{"dan@example.com"}), FormatContext(facts, 0); got != want {
		t.Errorf("identity-free set changed:\ngot:\n%s\nwant:\n%s", got, want)
	}
}

func TestFormatContextFor_LabelsAskerAndTeammateByName(t *testing.T) {
	facts := []types.Fact{
		personFact(t, "2026/09/01 10:00", "dan@example.com", "dan@laptop", "shipping the wiki"),
		personFact(t, "2026/09/01 14:00", "evan", "evan", "this is broken and I'm angry"),
	}
	got := FormatContextFor(facts, 0, []string{"dan@laptop", "dan@example.com"})
	for _, want := range []string{
		"--- Conversation at 10:00 (from dan@example.com, the asker) ---",
		"--- Conversation at 14:00 (from evan) ---",
		"] evan: this is broken and I'm angry",
		"] dan@example.com: shipping the wiki",
		`"I", "me" and "my" in the question mean the asker`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
}

// Owner is the person; the author stamp is a device of that person. A
// pre-canonicalization fact owned by the stamp and a later one owned by the
// account are both the asker's, shown under one name so one person never
// reads as two.
func TestFormatContextFor_EitherSpellingOfAskerIsOnePerson(t *testing.T) {
	facts := []types.Fact{
		personFact(t, "2026/05/01 09:00", "dan@laptop", "dan@laptop", "old fact"),
		personFact(t, "2026/09/01 09:00", "dan@example.com", "dan@laptop", "new fact"),
		personFact(t, "2026/09/02 09:00", "evan", "", "teammate fact"),
	}
	got := FormatContextFor(facts, 0, []string{"dan@laptop", "dan@example.com"})
	if strings.Contains(got, "dan@laptop") {
		t.Errorf("asker shown under the device stamp as well as the account:\n%s", got)
	}
	if n := strings.Count(got, "(from dan@example.com, the asker)"); n != 2 {
		t.Errorf("want both asker groups under one name, got %d:\n%s", n, got)
	}
}

// Owner-less facts fall back to the author stamp.
func TestFactPerson_FallsBackToStamp(t *testing.T) {
	if got := factPerson(types.Fact{CallerUser: "evan"}); got != "evan" {
		t.Errorf("factPerson = %q, want evan", got)
	}
	if got := factPerson(types.Fact{Metadata: map[string]string{"caller_user": "evan"}}); got != "evan" {
		t.Errorf("factPerson from metadata = %q, want evan", got)
	}
	if got := factPerson(types.Fact{OwnerUser: "evan@example.com", CallerUser: "evan@box"}); got != "evan@example.com" {
		t.Errorf("factPerson = %q, want the owner", got)
	}
}

// Two people's facts minutes apart would share an auto-session by time
// proximity; a group carries one label, so it must not span people.
func TestFormatContextFor_AutoSessionsNeverSpanPeople(t *testing.T) {
	facts := []types.Fact{
		personFact(t, "2026/09/01 10:00", "dan@example.com", "", "mine"),
		personFact(t, "2026/09/01 10:02", "evan", "", "theirs"),
	}
	got := FormatContextFor(facts, 0, []string{"dan@example.com"})
	if n := strings.Count(got, "--- Conversation at"); n != 2 {
		t.Errorf("want 2 groups, got %d:\n%s", n, got)
	}
}

// One person who is not the asker still gets labeled — otherwise a
// teammate's shared space reads as the asker's own memory.
func TestFormatContextFor_SingleTeammateIsLabeled(t *testing.T) {
	facts := []types.Fact{
		personFact(t, "2026/09/01 10:00", "evan", "", "chose WorkOS"),
		personFact(t, "2026/09/01 10:05", "evan", "", "free to 1M MAU"),
	}
	got := FormatContextFor(facts, 0, []string{"dan@example.com"})
	if !strings.Contains(got, "(from evan)") {
		t.Errorf("teammate-only set should be labeled:\n%s", got)
	}
}

// Without a known asker there is nothing to match spellings against, so
// nothing is labeled: one person's stamp and account would read as two.
func TestFormatContextFor_NoAskerLabelsNothing(t *testing.T) {
	facts := []types.Fact{
		personFact(t, "2026/09/01 10:00", "dan@laptop", "", "a"),
		personFact(t, "2026/09/01 14:00", "dan@example.com", "", "b"),
	}
	got := FormatContextFor(facts, 0, nil)
	if strings.Contains(got, "from ") || strings.Contains(got, "more than one person") {
		t.Errorf("labeled without an asker:\n%s", got)
	}
}

// Labels combine with the agent tag conversations already carry.
func TestFormatContextFor_PersonAndAgentShareHeader(t *testing.T) {
	a := personFact(t, "2026/09/01 10:00", "dan@example.com", "", "mine")
	a.Metadata = map[string]string{"caller_agent": "claude-code"}
	b := personFact(t, "2026/09/01 14:00", "evan", "", "theirs")
	b.Metadata = map[string]string{"caller_agent": "codex-cli"}
	got := FormatContextFor([]types.Fact{a, b}, 0, []string{"dan@example.com"})
	for _, want := range []string{"(from dan@example.com, the asker, claude-code)", "(from evan, codex-cli)"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
}

// With no asker known, a single-author set must not gain labels: that is
// every solo user on a path that doesn't pass an asker.
func TestFormatContext_SingleAuthorNoAskerIsUnchanged(t *testing.T) {
	facts := []types.Fact{
		personFact(t, "2026/09/01 10:00", "dan@example.com", "dan@laptop", "a"),
		personFact(t, "2026/09/01 10:05", "dan@example.com", "dan@laptop", "b"),
	}
	if got := FormatContext(facts, 0); strings.Contains(got, "from ") || strings.Contains(got, "more than one person") {
		t.Errorf("single-author set labeled without an asker:\n%s", got)
	}
}

// The label for the asker must not be a pronoun: people's lines are full of
// "you" addressed to their own assistant, and a "you" label collides with
// every one of them.
func TestFormatContextFor_PronounsStayInTheirOwnContext(t *testing.T) {
	facts := []types.Fact{
		personFact(t, "2026/09/01 10:00", "dan@example.com", "", "mine"),
		personFact(t, "2026/09/01 14:00", "evan", "", "i don't want you giving me esoteric commands"),
	}
	got := FormatContextFor(facts, 0, []string{"dan@example.com"})
	if strings.Contains(got, "from you") || strings.Contains(got, "] you:") {
		t.Errorf("asker labeled with a pronoun:\n%s", got)
	}
	if !strings.Contains(got, pronounClause) {
		t.Errorf("missing pronoun clause:\n%s", got)
	}
}

// A solo asker whose facts carry both spellings — device stamp on older
// facts, account on newer ones — is one person: no labels, no preamble, and
// a contiguous conversation is not split by spelling.
func TestFormatContextFor_AskerUnderTwoSpellingsIsUnchanged(t *testing.T) {
	facts := []types.Fact{
		personFact(t, "2026/05/01 09:00", "dan@laptop", "dan@laptop", "old fact"),
		personFact(t, "2026/05/01 09:05", "dan@example.com", "dan@laptop", "new fact"),
	}
	got := FormatContextFor(facts, 0, []string{"dan@laptop", "dan@example.com"})
	if want := FormatContextFor(facts, 0, nil); got != want {
		t.Errorf("two-spelling solo asker changed:\ngot:\n%s\nwant:\n%s", got, want)
	}
	if strings.Contains(got, "more than one person") {
		t.Errorf("solo asker treated as several people:\n%s", got)
	}
}

// With display names, people are labeled by name; two people who share a
// name keep their accounts beside it so they never read as one person.
func TestFormatContextNamed_UsesDisplayNames(t *testing.T) {
	names := map[string]string{
		"u_1@acme.example": "Dana Ruiz",
		"u_2@acme.example": "Evan Ito",
		"u_3@acme.example": "Evan Ito",
	}
	facts := []types.Fact{
		personFact(t, "2026/09/01 10:00", "u_1@acme.example", "", "shipping the wiki"),
		personFact(t, "2026/09/01 14:00", "u_2@acme.example", "", "chose WorkOS"),
		personFact(t, "2026/09/02 14:00", "u_3@acme.example", "", "free to 1M MAU"),
		personFact(t, "2026/09/03 14:00", "carol@example.com", "", "unnamed"),
	}
	got := FormatContextNamed(facts, 0, []string{"u_1@acme.example"}, func(a string) string { return names[a] })
	for _, want := range []string{
		"(from Dana Ruiz, the asker)",
		"] Dana Ruiz: shipping the wiki",
		"(from Evan Ito <u_2@acme.example>)",
		"(from Evan Ito <u_3@acme.example>)",
		"(from carol@example.com)",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
}

// A narrated line is shmem's paraphrase, not anyone's words: it keeps
// its speaker's name, marked [narrated], and its bookkeeping metadata
// stays out of the context.
func TestFormatContextFor_NarratedLines(t *testing.T) {
	narrated := func(f types.Fact) types.Fact {
		f.Metadata = map[string]string{types.MetaNarrated: "true", "distilled_from": "a,b,c", "redacted_by": "narration"}
		return f
	}
	agent := narrated(types.Fact{Content: "Agent raised the batch size.", Source: types.SourceLLM, Timestamp: ts(t, "2026/09/01 14:01"), OwnerUser: "evan", CallerUser: "evan"})
	facts := []types.Fact{
		personFact(t, "2026/09/01 10:00", "dan@example.com", "dan@laptop", "shipping the wiki"),
		narrated(personFact(t, "2026/09/01 14:00", "evan", "evan", "User asked why the importer drops rows.")),
		agent,
	}
	got := FormatContextFor(facts, 0, []string{"dan@laptop", "dan@example.com"})
	for _, want := range []string{"evan [narrated]: User asked why the importer drops rows.", "[narrated] Agent raised the batch size."} {
		if !strings.Contains(got, want) {
			t.Errorf("context lacks %q:\n%s", want, got)
		}
	}
	for _, leak := range []string{"distilled_from", "redacted_by", "narrated=true"} {
		if strings.Contains(got, leak) {
			t.Errorf("context carries %q:\n%s", leak, got)
		}
	}
}
