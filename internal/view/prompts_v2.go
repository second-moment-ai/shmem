package view

import (
	"encoding/json"
	"fmt"
	"strings"
)

// episodePrompt digests whole sessions, one digest each, and routes each
// to the rows it informs. It sees a session's records together, so the
// digest can say how the session ended and why.
const episodePrompt = `You maintain a keyed memory view over an AI agent's past work sessions. For each session below, write a digest, route it to the rows it informs, and copy out the rules people stated.

KEYS name what a row is about, as kind:name in lowercase with hyphens:
- task:<family>     the kind of work and the setting it arrives in, named so that sessions of the same kind share it across repos, customers and datasets (task:release, task:bugfix-with-hidden-tests, task:crm-workflow, task:data-room-analysis). Every session gets exactly one task: key.
- project:<name>    the repo, product, dataset or environment worked on
- person:<name>     a person the work is for or who states preferences; the human working with the agent is person:user
- org:<name>        an organization or customer the work is for
- scope:<where>     where a rule applies: scope:changelog, scope:commit-messages, scope:python-tests, scope:global
Reuse an existing key whenever one fits; create one only for a subject no existing key covers. Keep keys broad: a row should gather many sessions over time.

DIGEST: 8 to 20 terse lines for a future agent doing similar work:
- the request: who asked, in what setting, and what for; quote the request's distinctive opening words so a similar request can be recognized;
- the sources the agent found decisive (a policy, a message, a spec, a file), and any conflict between sources and how it was resolved;
- what the agent did, and the final deliverable in enough detail that passing and failing sessions of the same kind can be compared later: the exact values, recipients, sections, names and files it contained, and what it left out;
- what the requester corrected, rejected, asked for again, or approved, in their words when short;
- the outcome (a verifier or test result, the requester's acceptance or complaint) and, when the records show it, the decisive reason it passed or failed.
Generalize routine activity; keep names, paths, commands and versions exactly.

A "session" whose id starts with notes- is a batch of separate notes, not one conversation: digest it as what each note says, grouped by subject, keeping every name; give it the keys of all the subjects it covers (a person:, org: or project: key per requester or repo named), and the most common task: key.

OUTCOME: "success" or "failure" when the records show how the session ended, else "".

EXCEPTIONS are rules, preferences and decisions a future agent must follow: something the user or another person asked for, forbade, preferred, corrected, or decided, including standing instructions ("going forward", "always", "by default"). Copy each VERBATIM from its record: the exact words, one sentence or clause. In "who", name whom it applies to or who stated it when the record says, else "". In "key", give the narrowest row it applies to (a scope:, person: or org: key, or the session's task: key). The agent's own plans and ordinary activity are not exceptions.
%s
EXISTING KEYS:
%s

SESSIONS (records: [index] (speaker) time; content):
%s

Reply with JSON only, no prose, in this shape:
{"sessions":[{"session":"<id as given>","outcome":"failure","keys":["task:release","project:api"],"digest":"...","exceptions":[{"fact":3,"key":"scope:changelog","kind":"preference","who":"","text":"<exact words from record 3>"}]}]}
One entry per session given, in order. "kind" is preference, rule, or decision.`

// earlierPartsNote introduces digests of sessions whose earlier records
// were read before; the new digest replaces the old one.
const earlierPartsNote = `
Some sessions continue from records read earlier. Their earlier digest is given under the session; write a digest of the WHOLE session (earlier digest plus the new records), keeping its keys unless the new records show better ones.
`

// dreamPrompt re-synthesizes a row from its full history.
const dreamPrompt = `You maintain one row of a memory view, keyed %s. Below is the row's history: a digest of every past session routed to it, oldest first, with the session's outcome where known, and the rules people stated, verbatim. Rewrite the row from this history for a future agent about to do similar work.

%s
HISTORY (%d sessions: %d succeeded, %d failed, %d unknown):
%s
%s
Reply with the row only.`

// foldPrompt updates a row from its current text and the sessions since
// it was written, when the full history doesn't fit in one call.
const foldPrompt = `You maintain one row of a memory view, keyed %s. The CURRENT ROW was written from older sessions. Update it with the NEW SESSIONS below (digests, oldest first, with outcomes where known) and the rules people stated, verbatim.

%s
CURRENT ROW:
%s

NEW SESSIONS (%d):
%s
%s
Reply with the updated row only.`

// rowSections is the shape of a row, shared by dream and fold.
const rowSections = `Write these sections, as short plain lines under each label, skipping a section with nothing to say:
Recognize: what requests and settings this row covers, in the words such requests use.
Standing rules: preferences and requirements people stated that a future agent must apply without being told again. Include every rule stated as standing ("going forward", "by default", "always", "for future work"), even if stated once, and turn each correction a requester made into the rule it implies for future work of this kind (asked to add a runnable example for a new API: "new public APIs get a runnable example"), marked "inferred". One line each: the rule, then in brackets whom or where it applies, how many sessions stated or enforced it, and the latest date. When rules conflict, the later wins unless the earlier was scoped narrower; say which supersedes which.
What works: steps, checks and conventions from sessions that succeeded.
What fails: mistakes and omissions from sessions that failed, and why they failed when the history shows it. Compare the deliverables of passing and failing sessions of the same request: what did the passing ones contain or do that the failing ones did not, and the reverse? State only differences the digests show.
Facts: names, paths, commands, versions and current state worth knowing.

- Lessons, not a log: generalize across sessions and give counts. Keep every standing rule; for the other sections, prefer what recurs.
- Keep names, paths, commands, versions and short quotes exactly.
- At most %d words. No heading, no preamble.
`

// lessonPrompt writes the cross-row lesson layer from the rows.
const lessonPrompt = `Below are the rows of a memory view, each synthesized from past sessions about one subject: a task family, project, person, organization, or scope. Write the view's cross-cutting lessons for a future agent starting ANY task: what recurs across rows or applies beyond the row it was learned on.

Write these sections, as short plain lines under each label:
Standing preferences: for each person or organization (the user included) whose preferences apply across projects or tasks, ALL their current preferences, one per line, each with its scope, how many rows or sessions show it, and the latest date, including those stated once as standing instructions and those the rows infer from corrections. A person's preferences often accumulate one per session across many projects: list every one, not only the frequent ones. When preferences conflict, the later wins unless the earlier was scoped narrower; say which supersedes which.
Universal lessons: lessons that held across several task families (what makes work succeed or fail), each with how many families show it.

- Only what the rows support; give counts. Keep names, paths and short quotes exactly.
- At most %d words. No heading, no preamble.

ROWS:
%s

Reply with the lessons only.`

// lessonMergePrompt combines partial lesson sets written from disjoint
// groups of rows.
const lessonMergePrompt = `Below are partial lesson sets for one memory view, each written from a different group of its rows. Combine them into one, in the same sections (Standing preferences; Universal lessons): merge duplicates and add their counts, keep the later of conflicting preferences unless the earlier was scoped narrower, and keep names, paths and quotes exactly. At most %d words. No heading, no preamble.

PARTIAL LESSON SETS:
%s

Reply with the combined lessons only.`

// episodeReply is the episode call's JSON.
type episodeReply struct {
	Sessions []struct {
		Session    string   `json:"session"`
		Outcome    string   `json:"outcome"`
		Keys       []string `json:"keys"`
		Digest     flexText `json:"digest"`
		Exceptions []struct {
			Fact int    `json:"fact"`
			Key  string `json:"key"`
			Kind string `json:"kind"`
			Who  string `json:"who"`
			Text string `json:"text"`
		} `json:"exceptions"`
	} `json:"sessions"`
}

func parseEpisodeReply(out string) (episodeReply, error) {
	var r episodeReply
	body := jsonObject(out)
	if body == "" {
		return r, fmt.Errorf("view: episode reply has no JSON object")
	}
	if err := json.Unmarshal([]byte(body), &r); err != nil {
		return r, fmt.Errorf("view: episode reply: %w", err)
	}
	return r, nil
}

// flexText is a string a model may also write as a list of lines.
type flexText string

func (t *flexText) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err == nil {
		*t = flexText(s)
		return nil
	}
	var lines []string
	if err := json.Unmarshal(b, &lines); err != nil {
		return err
	}
	*t = flexText(strings.Join(lines, "\n"))
	return nil
}

// normalizeOutcome maps a model-written outcome to success, failure or "".
func normalizeOutcome(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	switch {
	case strings.HasPrefix(s, "succ"), s == "pass", s == "passed":
		return "success"
	case strings.HasPrefix(s, "fail"):
		return "failure"
	}
	return ""
}

// keysPrompt folds new keys into existing ones, or into each other, when
// they name the same subject.
const keysPrompt = `You maintain the keys of a memory view. Each key names a row that gathers past sessions about one subject (task: a kind of work, project:, person:, org:, scope:). Rows should be broad: sessions of the same kind of work belong on one task: row, the same repo or product on one project: row.

NEW KEYS were just proposed, each with an example of a session routed to it. For each new key, give the key it should be: an EXISTING KEY that names the same subject, else another new key that names the same subject (pick one per group, the clearest), else itself. Only merge keys of the same kind that mean the same thing; a narrower subject that deserves its own row keeps its key.

EXISTING KEYS:
%s

NEW KEYS:
%s

Reply with JSON only: {"map":{"<new key>":"<key it should be>"}}`
