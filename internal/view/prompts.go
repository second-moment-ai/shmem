package view

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/second-moment-ai/shmem/internal/types"
)

// routePrompt asks for one batch's routing, exceptions and notes in a
// single call.
const routePrompt = `You maintain a keyed memory view over an AI coding agent's work records. Route the records below to the rows they inform, copy out the exceptions, and write notes.

KEYS name what a row is about, as kind:name in lowercase with hyphens:
- project:<repo or project name>   what it is, how it is built, tested, deployed, its state
- person:<name>                    a person's role and habits; the human working with the agent is person:user
- task:<family>                    a recurring kind of work (task:release, task:db-migration, task:code-review)
- scope:<where a rule applies>     scope:commit-messages, scope:python-tests, scope:frontend-styling, scope:global
Reuse an existing key whenever one fits. Create a new key only for a subject no existing key covers, and keep keys broad: a row should gather many records over time, not one.

EXCEPTIONS are rules, preferences and decisions a future agent must follow exactly: something the user or another person asked for, forbade, preferred, corrected, or decided, even if said only once or in passing, including one a record reports someone stated. Copy each one VERBATIM from its record: the exact words, one sentence or clause, no paraphrase. In "who", name whom it applies to or who stated it when the record says (a person, their team or organization, a client), else "". Route it to the narrowest key it applies to (a scope: key for a rule about one kind of work, or the person: key of whoever stated it). Ordinary activity (what was run, read, found or fixed) is not an exception, nor is the agent's own plan.

NOTES are everything else worth remembering, per key: a terse digest of what the records add (what things are, how they are done, decisions' context, state reached). Generalize; skip routine noise (file listings, test runs that passed, retries). Keep names, paths, commands and versions exactly. Write "" when a key gets exceptions but nothing else.

EXISTING KEYS:
%s

RECORDS (each: [index] (speaker) time, session; content):
%s

Reply with JSON only, no prose, in this shape:
{"rows":[{"key":"scope:commit-messages","facts":[0,3],"notes":"...","exceptions":[{"fact":3,"kind":"preference","who":"","text":"<exact words from record 3>"}]}]}
"facts" lists every record routed to the row. "kind" is preference, rule, or decision. Records with nothing worth keeping go in no row. Reply {"rows":[]} if none.`

// mergePrompt folds pending notes into a row's summary.
const mergePrompt = `You maintain one row of a memory view, keyed %s. Update its summary with the new notes.

- Merge and generalize: the summary says how things are, not what happened when. Drop what newer notes supersede; when notes conflict, the newer one wins.
- Keep names, paths, commands and versions exactly.
- At most %d words, as short plain lines. No heading, no preamble.
- Rules and preferences quoted verbatim are kept separately on this row; you need not repeat them.

CURRENT SUMMARY:
%s

NEW NOTES (oldest first):
%s

Reply with the updated summary only.`

// compactPrompt rebuilds a row's summary from all its notes at once.
const compactPrompt = `You maintain one row of a memory view, keyed %s. Write its summary from the notes below, which are everything routed to the row, oldest first.

- Generalize: the summary says how things are, not what happened when. When notes conflict, the newer one wins.
- Keep names, paths, commands and versions exactly.
- At most %d words, as short plain lines. No heading, no preamble.
- Rules and preferences quoted verbatim are kept separately on this row; you need not repeat them.

NOTES:
%s

Reply with the summary only.`

// summaryWords caps a row's summary.
const summaryWords = 220

// Per-record clip limits in a routing prompt. A user's words are where
// exceptions come from, so they get the most room; tool output the least.
const (
	clipUser  = 4000
	clipAgent = 1500
	clipTool  = 400
)

type batchRecord struct {
	fact    types.Fact
	session string
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	cut := n
	for cut > 0 && cut < len(s) && (s[cut]&0xC0) == 0x80 {
		cut--
	}
	return s[:cut] + " …[clipped]"
}

func clipFor(f types.Fact) int {
	switch types.Speaker(f) {
	case types.SourceUser:
		return clipUser
	case types.SourceTool:
		return clipTool
	}
	return clipAgent
}

func formatRecord(i int, r batchRecord) string {
	session := r.session
	if session == "" {
		session = "-"
	}
	return fmt.Sprintf("[%d] (%s) %s, session %s; %s\n", i, types.Speaker(r.fact),
		r.fact.Timestamp.UTC().Format(time.RFC3339), session, clip(r.fact.Content, clipFor(r.fact)))
}

func recordChars(r batchRecord) int {
	return min(len(r.fact.Content), clipFor(r.fact)) + 80
}

// routeReply is the routing call's JSON.
type routeReply struct {
	Rows []struct {
		Key        string `json:"key"`
		Facts      []int  `json:"facts"`
		Notes      string `json:"notes"`
		Exceptions []struct {
			Fact int    `json:"fact"`
			Kind string `json:"kind"`
			Who  string `json:"who"`
			Text string `json:"text"`
		} `json:"exceptions"`
	} `json:"rows"`
}

func parseRouteReply(out string) (routeReply, error) {
	var r routeReply
	body := jsonObject(out)
	if body == "" {
		return r, fmt.Errorf("view: routing reply has no JSON object")
	}
	if err := json.Unmarshal([]byte(body), &r); err != nil {
		return r, fmt.Errorf("view: routing reply: %w", err)
	}
	return r, nil
}

// jsonObject returns the outermost {...} in s, skipping a think block
// or code fence around it.
func jsonObject(s string) string {
	if _, after, ok := strings.Cut(s, "</think>"); ok {
		s = after
	}
	i := strings.Index(s, "{")
	j := strings.LastIndex(s, "}")
	if i < 0 || j < i {
		return ""
	}
	return s[i : j+1]
}

var (
	keyPartRe = regexp.MustCompile(`[^a-z0-9._/-]+`)
	knownKind = map[string]bool{"project": true, "person": true, "org": true, "task": true, "scope": true, "lesson": true}
)

// normalizeKey makes a model-written key canonical: lowercase, a known
// kind, hyphens for spaces. A key without a known kind becomes a topic.
func normalizeKey(k string) string {
	k = strings.ToLower(strings.TrimSpace(k))
	kind, name, ok := strings.Cut(k, ":")
	kind = strings.TrimSpace(kind)
	if !ok {
		kind, name = "topic", k
	} else if !knownKind[kind] {
		name = kind + "-" + name
		kind = "topic"
	}
	name = strings.Trim(keyPartRe.ReplaceAllString(strings.TrimSpace(name), "-"), "-")
	if name == "" {
		return ""
	}
	if len(name) > 60 {
		name = name[:60]
	}
	return kind + ":" + name
}

var spaceRe = regexp.MustCompile(`\s+`)

// verbatimIn reports whether quote appears in content as written,
// ignoring differences in whitespace, case, and surrounding quotes or
// trailing punctuation.
func verbatimIn(quote, content string) bool {
	q := strings.ToLower(spaceRe.ReplaceAllString(strings.TrimSpace(quote), " "))
	q = strings.Trim(q, "\"'`“”‘’ ")
	q = strings.TrimRight(q, ".!;,")
	if len(q) < 4 {
		return false
	}
	c := strings.ToLower(spaceRe.ReplaceAllString(content, " "))
	return strings.Contains(c, q)
}
