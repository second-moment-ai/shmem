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
- how the session ended: the agent's last action, and anything it left unfinished, uncommitted or still running;
- the outcome (a verifier or test result, the requester's acceptance or complaint) and, when the records show it, the decisive reason it passed or failed.
Generalize routine activity; keep names, paths, commands and versions exactly.

When a session's header names its task family, that is its task: key; don't give it another.

A "session" whose id starts with notes- is a batch of separate notes, not one conversation: digest it as what each note says, grouped by subject, keeping every name; give it the keys of all the subjects it covers (a person:, org: or project: key per requester or repo named), and the most common task: key.

OUTCOME: "success" or "failure" only when a party other than the agent reports the result: a verifier or grader, a test or CI run, or the requester accepting, rejecting or complaining. The agent's own claims ("done", "saved and verified", a read-back it did itself) are not an outcome. Else "".

EVIDENCE: the indexes of the records a later agent comparing sessions of this kind would want to read verbatim. "deliverable": the records that produced the final result (the last write, save, send, create or call of each object or file, the final answer or reply), at most 4. "sources": the records that decided what the right result was (a policy, a message, a spec, a schema, an error, the verifier's report), at most 4.

EXCEPTIONS are rules, preferences and decisions a future agent must follow: something the user or another person asked for, forbade, preferred, corrected, or decided, including standing instructions ("going forward", "always", "by default"). Copy each VERBATIM from its record: the exact words, one sentence or clause. In "who", name whom it applies to or who stated it when the record says, else "". In "key", give the narrowest row it applies to: the project: key when it is about one repo, product or dataset; a person: or org: key when it is a person's or organization's preference across their work; a scope: key when it applies to one kind of artifact everywhere; the session's task: key only for a rule about that kind of work in general. The agent's own plans and ordinary activity are not exceptions.
%s
EXISTING KEYS:
%s

SESSIONS (records: [index] (speaker) time; content):
%s

Reply with JSON only, no prose, in this shape:
{"sessions":[{"session":"<id as given>","outcome":"failure","keys":["task:release","project:api"],"digest":"...","evidence":{"deliverable":[41],"sources":[7,12]},"exceptions":[{"fact":3,"key":"scope:changelog","kind":"preference","who":"","text":"<exact words from record 3>"}]}]}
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

// rowFactsLine is rowSections' last section; drilled rows add theirs after it.
const rowFactsLine = "Facts: names, paths, commands, versions and current state worth knowing.\n"

// rowSections is the shape of a row, shared by dream and fold.
const rowSections = `Write these sections, as short plain lines under each label, skipping a section with nothing to say:
Recognize: what requests and settings this row covers, in the words such requests use.
Standing rules: preferences and requirements people stated that a future agent must apply without being told again. Include every rule stated as standing ("going forward", "by default", "always", "for future work"), even if stated once, and turn each correction a requester made into the rule it implies for future work of this kind (asked to add a runnable example for a new API: "new public APIs get a runnable example"), marked "inferred" and followed by the ids of the sessions that show it. One line each: the rule, then in brackets whom or where it applies, how many sessions stated or enforced it, and the latest date. When rules conflict, the later wins unless the earlier was scoped narrower; say which supersedes which. When sources the sessions read conflicted (a person's own message and a second-hand note about them, a policy and a later message, two people), state which source outranks which and why, as a rule marked "inferred" with the ids of the sessions that show the conflict, unless passing sessions followed each side (then it is a split record, below). Word a rule about what a deliverable must contain as a check a reviewer could apply to the finished work, with the concrete acceptance test the evidence supports: not "follow the release process" but "the version in pyproject.toml and the top changelog heading both name the new tag".
What works: steps, checks and conventions from sessions that succeeded.
What fails: mistakes and omissions from sessions that failed, and why they failed when the history shows it. Compare the deliverables of passing and failing sessions of the same request: what did the passing ones contain or do that the failing ones did not, and the reverse? State only differences the digests show.
Facts: names, paths, commands, versions and current state worth knowing.

- Lessons, not a log: generalize across sessions and give counts. Keep every standing rule; for the other sections, prefer what recurs.
- A split record is not a single-method rule. When passing sessions used different methods, sources, values or variants, or one method both passed and failed, never write "use only X" or "ignore Y" in any section: name each variant, which sessions passed and which failed with it and when, and what distinguishes them (date, requester, data source, wording of the request); if nothing in the history distinguishes them, say plainly that the choice is unresolved. A rule inferred from failures alone never overrides what a passing session did.
- Keep names, paths, commands, versions and short quotes exactly.
- At most %d words. No heading, no preamble.
`

// drillNote introduces the raw records a task row's rewrite sees when its
// history has failures: what selected sessions delivered and the sources
// their outcome turned on, verbatim.
const drillNote = `
RAW RECORDS of selected sessions, verbatim (clipped), in session order: for each, what it delivered, the sources its outcome turned on, and its last records ([end]: how it ended). Digests paraphrase; these show the exact payloads, fields, values, recipients and wording. Use them to find what decided pass or fail: compare passing deliverables with failing ones field by field, and each deliverable with the sources it followed or ignored. When no session passed, compare the failures with each other and with the sources, and give the likely causes, marked inferred. Look also at the agent's own conduct in failing sessions, apart from the solution: how it ended its turn, and whether what it delivered could be used exactly as delivered.
%s
`

// drillSections are the extra sections of a row rewritten with raw records.
const drillSections = `Decisive differences: what separated passing from failing sessions, from the raw records: the exact fields, values, payload shapes, recipients and wording; when none passed, the likely causes, marked inferred, with how many sessions show each.
Procedure: the steps, exact calls, commands and checks the evidence supports, in order, for the next attempt; each step's source in brackets. Where the record is split between variants, the step names the variants, the sessions that passed with each, and how to choose, not one alone.
Conduct hazards: ways the agent's own conduct, rather than the solution, lost or risked failing sessions in the raw records: how it ended its turn (work left uncommitted or unsaved, a background task or helper still running, a required final step skipped) and deliverables that could not be used exactly as delivered (an example, script or command that fails when run on its own). Each as a standing rule for any future attempt, with the sessions that show it; only hazards the records show, else write none.
`

// familiesPrompt assigns sessions to the registry of task families.
const familiesPrompt = `You maintain the task families of a memory view over an AI agent's past work sessions. A family is a kind of work and the setting it arrives in, named so that sessions of the same kind share it across repos, customers and datasets (task:release, task:bugfix-with-hidden-tests, task:crm-workflow, task:data-room-analysis). A family is one kind of request: sessions whose deliverable would be judged the same way. Variants of the same request (another customer, repo, file or value) belong to one family; different workflows that happen to use the same tools (drafting a proposal and processing a contract in the same CRM) are different families. A family should gather many sessions over time.

FAMILIES (key: what it covers):
%s

SESSIONS (id: opening records):
%s

Assign every session to a family. Use an existing family when the session is the kind of request its description names, not merely work in the same setting or with the same tools (a feature request is not a bug fix; a question is not an implementation). Never create a catch-all family named for an environment, tool or format (task:terminal-task, task:mcp-tasks, task:misc): name the kind of request. Create a new family only when none fits: key task:<name> in lowercase with hyphens, and a one-line description of the requests and setting it covers, in words such requests use, broad enough for future variants. Never rename or redefine an existing family.

Reply with JSON only: {"new":[{"key":"task:<name>","description":"..."}],"assign":{"<session id>":"task:<name>"}}`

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

// conductPrompt writes the lesson layer's second row, lesson:conduct,
// from the rows: hazards in the agent's own conduct. It is its own row
// so that it never crowds preferences out of lesson:global's budget.
const conductPrompt = `Below are the rows of a memory view, each synthesized from past sessions about one subject: a task family, project, person, organization, or scope. Write the view's conduct hazards for a future agent starting ANY task: the standing rules the rows' "Conduct hazards" and failures state about the agent's own conduct, apart from any solution.

Write one section, as short plain lines under its label:
Conduct hazards: how a session must end (what must be committed, saved, finished or stopped first) and what a deliverable must satisfy to be used exactly as delivered; each with the rows or sessions that show it, including a hazard only one row shows, since it applies to any task. Leave out preferences about the content of the work: the rest of the view states those.

- Only what the rows support; give counts. Keep names, paths and short quotes exactly.
- At most %d words. No heading, no preamble.

ROWS:
%s

Reply with the hazards only.`

// lessonMergePrompt combines partial lesson sets written from disjoint
// groups of rows.
const lessonMergePrompt = `Below are partial lesson sets for one memory view, each written from a different group of its rows. Combine them into one, in the same sections (%s): merge duplicates and add their counts, keep every tag like (G3) at the end of its line, keep the later of conflicting preferences unless the earlier was scoped narrower, and keep names, paths and quotes exactly. At most %d words. No heading, no preamble.

PARTIAL LESSON SETS:
%s

Reply with the combined lessons only.`

// episodeReply is the episode call's JSON.
type episodeReply struct {
	Sessions []struct {
		Session  string   `json:"session"`
		Outcome  string   `json:"outcome"`
		Keys     []string `json:"keys"`
		Digest   flexText `json:"digest"`
		Evidence struct {
			Deliverable []int `json:"deliverable"`
			Sources     []int `json:"sources"`
		} `json:"evidence"`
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
