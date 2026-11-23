package qa

import (
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/types"
)

// Tests for surfacing fact metadata to the synthesis model.
//
// The defect these cover: retrieval used fact.Metadata to filter and then
// FormatContext dropped it, so the model saw only "[15:04] <content>". On an
// apache/datafusion corpus that produced a confidently wrong answer — "which
// open PRs are approved but unmerged?" named a PR that had merged in December
// 2023, because `state` and `merged_at` never reached the model.
//
// The load-bearing test in this file is the regression guard: facts without
// metadata must format byte-identically to before, or this change silently
// rewrites the prompt for every personal-memory user and every benchmark run.

func ts(t *testing.T, s string) time.Time {
	t.Helper()
	parsed, err := time.Parse("2006/01/02 15:04", s)
	if err != nil {
		t.Fatalf("bad timestamp %q: %v", s, err)
	}
	return parsed
}

func TestFactAttribution_RendersKnownKeysInOrder(t *testing.T) {
	f := types.Fact{
		Content: "PR #24471 in apache/datafusion",
		Metadata: map[string]string{
			"kind": "pull_request", "number": "24471", "author": "nuno-faria",
			"state": "open", "labels": "documentation", "url": "https://example/24471",
		},
	}
	got := factAttribution(f, nil)

	// Deterministic order: high-signal keys lead, so the model sees what
	// discriminates before it sees a URL.
	want := "(kind=pull_request, #24471, author=nuno-faria, state=open, labels=documentation, url=https://example/24471)"
	if got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}

// An unfamiliar corpus must not have its metadata silently dropped just
// because we didn't anticipate its schema.
func TestFactAttribution_UnknownKeysAppendedAlphabetically(t *testing.T) {
	f := types.Fact{Metadata: map[string]string{
		"state": "open", "zebra": "z", "alpha": "a", "middle": "m",
	}}
	got := factAttribution(f, nil)
	want := "(state=open, alpha=a, middle=m, zebra=z)"
	if got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}

// shmem injects caller_agent/caller_user into the metadata map on every
// insert, so without exclusion these would appear on 100% of facts and
// crowd out the fields that actually discriminate.
func TestFactAttribution_StructuralKeysNeverLeak(t *testing.T) {
	f := types.Fact{Metadata: map[string]string{
		"session_id": "s1", "turn_idx": "3",
		"caller_agent": "claude-code", "caller_user": "alice@host",
		"state": "open",
	}}
	got := factAttribution(f, nil)
	if got != "(state=open)" {
		t.Errorf("structural keys leaked into attribution: %s", got)
	}
}

// A fact whose only metadata is structural has no provenance to show, and
// must not render an empty "()".
func TestFactAttribution_OnlyStructuralRendersNothing(t *testing.T) {
	f := types.Fact{Metadata: map[string]string{
		"session_id": "s1", "turn_idx": "3", "caller_agent": "claude-code",
	}}
	if got := factAttribution(f, nil); got != "" {
		t.Errorf("want empty, got %q", got)
	}
	if got := factAttribution(types.Fact{}, nil); got != "" {
		t.Errorf("nil metadata should render nothing, got %q", got)
	}
	// Empty values carry no information and shouldn't produce "key=".
	if got := factAttribution(types.Fact{Metadata: map[string]string{"state": ""}}, nil); got != "" {
		t.Errorf("empty value should render nothing, got %q", got)
	}
}

// THE REGRESSION GUARD. Personal memory and the LongMemEval corpus are plain
// conversational facts; if this test fails, the change is rewriting the
// synthesis prompt for every existing user.
func TestFormatContext_NoMetadataIsByteIdenticalToLegacyFormat(t *testing.T) {
	facts := []types.Fact{
		{Content: "I went to the gym today", Timestamp: ts(t, "2023/04/10 17:50")},
		{Content: "That's great!", Timestamp: ts(t, "2023/04/10 17:51")},
	}
	got := FormatContext(facts, 0)

	want := strings.Join([]string{
		"=== 2023/04/10 ===",
		"--- Conversation at 17:50 ---",
		"[17:50] I went to the gym today",
		"[17:51] That's great!",
		"",
		"",
	}, "\n")
	if got != want {
		t.Errorf("legacy format changed.\ngot:\n%q\nwant:\n%q", got, want)
	}
}

// The other half of the guard: a conversational fact carrying only the
// structural caller_agent keeps its "(claude-code)" session header.
func TestFormatContext_ConversationalFactKeepsAgentHeader(t *testing.T) {
	facts := []types.Fact{{
		Content:   "we decided on JWT",
		Timestamp: ts(t, "2023/04/10 17:50"),
		Metadata:  map[string]string{"caller_agent": "claude-code", "session_id": "s1"},
	}}
	got := FormatContext(facts, 0)
	if !strings.Contains(got, "--- Conversation at 17:50 (claude-code) ---") {
		t.Errorf("conversational framing lost:\n%s", got)
	}
	if strings.Contains(got, "(caller_agent=") {
		t.Errorf("caller_agent leaked into per-fact attribution:\n%s", got)
	}
}

// Ingested records are not dialogue turns, and labelling them "Conversation"
// tells the model to reason about them as such.
func TestFormatContext_ProvenanceFactsAreRecordsNotConversation(t *testing.T) {
	facts := []types.Fact{{
		Content:   "PR #24471 in apache/datafusion",
		Timestamp: ts(t, "2024/06/01 14:02"),
		Metadata: map[string]string{
			"kind": "pull_request", "number": "24471", "state": "open",
			"caller_agent": "claude-code", // the importer, not a speaker
		},
	}}
	got := FormatContext(facts, 0)

	if !strings.Contains(got, "--- Records from 14:02 ---") {
		t.Errorf("provenance facts should be framed as records:\n%s", got)
	}
	if strings.Contains(got, "Conversation at") {
		t.Errorf("records must not be framed as a conversation:\n%s", got)
	}
	// The importer's identity must not appear as if it were a speaker.
	if strings.Contains(got, "(claude-code)") {
		t.Errorf("importer agent leaked into the record header:\n%s", got)
	}
	if !strings.Contains(got, "(kind=pull_request, #24471, state=open)") {
		t.Errorf("attribution missing:\n%s", got)
	}
}

// A key with one identical value everywhere carries no signal about which
// record to trust — state it once instead of on all 79,523 records.
func TestFormatContext_ConstantMetadataHoistedToPreamble(t *testing.T) {
	facts := []types.Fact{
		{Content: "a", Timestamp: ts(t, "2024/06/01 14:02"),
			Metadata: map[string]string{"repo": "apache/datafusion", "state": "open"}},
		{Content: "b", Timestamp: ts(t, "2024/06/01 14:03"),
			Metadata: map[string]string{"repo": "apache/datafusion", "state": "merged"}},
	}
	got := FormatContext(facts, 0)

	if !strings.Contains(got, "(all records below: repo=apache/datafusion)") {
		t.Errorf("constant key not hoisted:\n%s", got)
	}
	if strings.Count(got, "repo=apache/datafusion") != 1 {
		t.Errorf("constant key should appear exactly once:\n%s", got)
	}
	// Varying keys are the discriminating information and must stay per-fact.
	if !strings.Contains(got, "(state=open)") || !strings.Contains(got, "(state=merged)") {
		t.Errorf("varying key must stay per-fact:\n%s", got)
	}
}

// A key present on only some records is itself a signal — hoisting it would
// erase the distinction between "has this field" and "doesn't".
func TestConstantMeta_PartialPresenceIsNotHoisted(t *testing.T) {
	facts := []types.Fact{
		{Metadata: map[string]string{"repo": "r", "merged_at": "2024-01-01"}},
		{Metadata: map[string]string{"repo": "r"}},
	}
	skip, preamble := constantMeta(facts)
	if skip["merged_at"] {
		t.Error("a key present on only some facts must not be hoisted")
	}
	if !skip["repo"] {
		t.Error("a key present on every fact with one value should be hoisted")
	}
	if len(preamble) != 1 || preamble[0] != "repo=r" {
		t.Errorf("unexpected preamble: %v", preamble)
	}
}

// With a single fact there is no "constant across the set" to speak of;
// hoisting would just move the attribution somewhere less useful.
func TestConstantMeta_SingleFactHoistsNothing(t *testing.T) {
	skip, preamble := constantMeta([]types.Fact{{Metadata: map[string]string{"repo": "r"}}})
	if skip != nil || preamble != nil {
		t.Errorf("single fact should hoist nothing, got %v / %v", skip, preamble)
	}
}

func TestBuildPrompt_HasIrrelevantRetrievalFallback(t *testing.T) {
	prompt := BuildPrompt("write a function that reverses a string", "unrelated context",
		QuestionDefault, "2024/01/15", false)

	// The observed failure was the model refusing on the grounds that the
	// context was unrelated, quoting the prompt back at the user.
	if !strings.Contains(prompt, "irrelevant retrieval is normal") {
		t.Errorf("prompt missing the irrelevant-retrieval fallback:\n%s", prompt)
	}
	if !strings.Contains(prompt, "attribution in parentheses") {
		t.Errorf("prompt should explain the per-record attribution:\n%s", prompt)
	}
}

// dedup_key is shmem's internal idempotency plumbing (written by
// internal/sync alongside caller_agent), not caller provenance. It restates
// kind/repo/number as one high-cardinality string and would otherwise appear
// on every ingested fact — real token cost for information already present.
func TestFactAttribution_DedupKeyExcluded(t *testing.T) {
	f := types.Fact{Metadata: map[string]string{
		"dedup_key": "apache/datafusion:pull_request:15591",
		"kind":      "pull_request",
		"number":    "15591",
	}}
	got := factAttribution(f, nil)
	if strings.Contains(got, "dedup_key") {
		t.Errorf("internal dedup_key leaked to the model: %s", got)
	}
	if got != "(kind=pull_request, #15591)" {
		t.Errorf("got %s", got)
	}
}

// project is shmem-injected too, but unlike the rest it is provenance the
// model cannot otherwise see — FormatContext never renders fact.Project.
func TestFactAttribution_ProjectIsKept(t *testing.T) {
	f := types.Fact{Metadata: map[string]string{"project": "datafusion", "state": "open"}}
	if got := factAttribution(f, nil); !strings.Contains(got, "project=datafusion") {
		t.Errorf("project should reach the model: %s", got)
	}
}

// Exercises the real metadata shape from the apache/datafusion corpus, so
// this test fails if a future change starts leaking plumbing on real data.
func TestFactAttribution_RealCorpusShape(t *testing.T) {
	f := types.Fact{
		Content:   "PR #15591 in apache/datafusion",
		Timestamp: ts(t, "2024/06/01 14:02"),
		Metadata: map[string]string{
			"additions": "3279", "author": "Rachelint", "caller_agent": "claude-code",
			"caller_user": "alice@sandcircle",
			"dedup_key":   "apache/datafusion:pull_request:15591",
			"deletions":   "347", "kind": "pull_request",
			"labels": "documentation,core", "number": "15591", "open": "true",
			"repo": "apache/datafusion", "reviewers": "Dandandan,alamb",
			"state": "open", "url": "https://github.com/apache/datafusion/pull/15591",
		},
	}
	got := factAttribution(f, nil)

	for _, leaked := range []string{"caller_agent", "caller_user", "dedup_key"} {
		if strings.Contains(got, leaked) {
			t.Errorf("%s leaked: %s", leaked, got)
		}
	}
	// The discriminating fields — the ones whose absence produced the wrong
	// "approved but unmerged" answer — must all be present.
	for _, want := range []string{"kind=pull_request", "#15591", "author=Rachelint", "state=open"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %s in: %s", want, got)
		}
	}
	// Unknown keys still get through, alphabetically after the known ones.
	if !strings.Contains(got, "additions=3279") || !strings.Contains(got, "deletions=347") {
		t.Errorf("unknown keys dropped: %s", got)
	}
}

// A captured agent message carries origin=agent. That is capture
// bookkeeping, not attribution, so it must not flip a conversation to
// "Records from" framing.
func TestOriginIsStructural(t *testing.T) {
	f := types.Fact{Metadata: map[string]string{"origin": "agent", "session_id": "s1"}}
	if hasAttribution(f) {
		t.Error("origin=agent counted as attribution")
	}
}
