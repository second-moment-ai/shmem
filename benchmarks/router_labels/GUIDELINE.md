# Template labelling guideline (v1)

Each sampled question gets `templates` (a list of zero or more of the eight
names below), `time_window` (null, or a phrase and whether it is explicit),
and `compound` (true when one ask holds several questions). Label the
question as an agent or user would type it to `shmem ask`: judge what
retrieval would help answer it, not the benchmark's category and not the
answer.

Labels are multi-label and liberal: add every template whose retrieval plan
would help. An empty list is still a valid label, for a question no plan
helps (general knowledge the memory cannot answer, or a broad survey such
as "summarise everything we covered").

This replaces guideline v0 (`GUIDELINE_v0.md`), under which the labels in
`labels_v0.jsonl` were made. What changed is listed at the end.

## Templates

1. `recent-activity` — return what happened most recently, or in a stated
   window, newest first. Fits a question about what was done lately ("Where
   did we leave off?", "What did I work on yesterday?"), and also a question
   about activity on a topic inside a stated or vague recent window ("What
   did I cook last weekend?", "Which bug did we fix recently?"). Not when the
   window dates a state ("What was my rent as of March?" is
   `status-latest`), and not when the question asks *for* a time ("When did
   I start the course?").
2. `keyword-lookup` — a keyword search on the question's topic is the plan.
   This is the template for a question about a specific topic (named things,
   technical terms, codes) that no intent template below covers: "Why does
   the export job skip archived rows?", "redis eviction policy", or a topic
   added to `recent-activity` ("What was the last thing I did on the
   billing page?"). The intent templates are `status-latest`,
   `prior-decision`, `procedure`, `locate` and `by-person`; when one of them
   already sets the plan, `keyword-lookup` is usually left off. A bare
   keyword string is the clearest case, but a full question qualifies too.
   Not for a question with no topic ("What was I doing last?"), or for
   general knowledge the memory cannot hold ("Write a function that reverses
   a list").
3. `prior-decision` — find whether something was decided, agreed, chosen,
   planned, set, or found, and what: "Did we settle on a framework?", "What
   deadline did I set for the launch?", "Why did she choose that agency?",
   "What does Lee plan to do after the move?", "What did the audit find?".
   "No record" is a valid answer. Not a recommendation the assistant gave
   ("Which hotel did you suggest?").
4. `procedure` — return how to do something, or how something was built or
   set up: steps, commands, configuration, a method. Fits "How do I rotate
   the signing key?", "How was the test fixture generated?", "How did you
   suggest I set up the cache?", "Any tips for getting the stain out?" (a
   concrete task). Not "How did you feel...", "How long...", "How many...",
   or soft advice with no task to perform.
5. `locate` — return where an artefact lives or what it is called: a file,
   path, URL, document, branch, script, results folder, config key or
   setting. Fits "Where is the deploy script?", "Which config keys control
   the cache?", "What settings did we use for the gateway?". Not physical
   places ("Where did I go on holiday?") and not contact details.
6. `status-latest` — return the current state of something whose answer
   changes over time, so newer facts override older ones: "What is the
   status of the migration?", "How many bikes do I own now?", "What time is
   my class?", "What was my rent as of March?". Present-tense holdings,
   counts, settings, schedules and habits count; stable traits and
   favourites ("What breed is my dog?") and questions fixed in the past
   ("What did I order in March?") do not.
7. `by-person` — filter or boost by a named person, or by the asker when the
   asker is the subject: "What did Priya say about the API?", "What was I
   working on?", "How many plants did I buy?". Not "we" or "our" (shared
   work is not one person's), not the assistant ("What did you recommend?")
   unless a person is also the subject, and not "I" or "me" used only as
   framing ("Can you remind me what you said about X?").
8. `exact-identifier` — the question looks things up by an ID or a code that
   should match literally: an issue or PR number, a hash, a decision ID, a
   version string, an instance name, or a short code naming part of a plan
   ("stage B2", "task (c)", "arm 3"). It need not be the whole key: "What is
   the state of task C2 and its review?" counts. Not product names, file
   names, or ordinary proper nouns.

## Tie rules

- `keyword-lookup` with an intent template: leave it off unless the topic
  is the main thing a keyword search would find and the intent template
  alone would miss it.
- `recent-activity` with `status-latest`: "current", "now" and "most recent"
  ask for a state (`status-latest`); "recently" and "lately" about what
  someone did add `recent-activity`.
- A plan ("What does she plan to...", "When do they plan to...") is a prior
  decision.
- `by-person`: in a two-person conversation benchmark the named speaker is a
  person; label it when the question is about what that person did, said,
  owns, feels, or prefers. In first-person benchmarks, "I/my/me" questions
  are `by-person` when the asker is the subject.

## time_window

null when the question states no time span. Otherwise an object
`{"phrase": "<words as written>", "explicit": true|false}`.

- `explicit` is true for a number and unit ("last 3 days", "two weeks
  ago"), a named calendar span ("yesterday", "last week", "in March", "this
  year"), or a date.
- Vague words ("recently", "lately", "a few weeks ago") are windows with
  `explicit` false. "current", "currently", "now" and "right now" are
  windows with `explicit` false when the question asks for a present state
  ("What do I currently pay?"); not when "current" is an attribute ("my
  current racket") or the question asks about the past.
- Questions that ask *for* a time ("When did...?", "How many days
  between...?") have no window unless they also state one. Words that order
  events ("first", "before X", "after the trip") are not windows. A future
  period that does not scope what is remembered ("for dinner this
  weekend") is not a window.
- A window can also carry `start` and `end`, computed from the asking time.
  Benchmark labels leave them out (see the README).

## compound

true when the ask holds several separate questions that an agent should
have split ("What schools did she attend, and how long was she on the
team?"). One question with alternatives ("Have I done this before, or is it
new?") or with several parts of one answer ("What time does it start and
end?") is not compound.

## masked (not committed)

Router experiments embed a masked copy of each question. Masked text is
kept out of the repo with the question text. The rules: people's names and
handles, and the pronouns I, me, my, we, us, our, and "the user", become
`<PERSON>`; named projects, products, companies, organisations, named groups
and events, and titles of works become `<PROJECT>`; time phrases and dates
become `<TIME>`; IDs and version strings become `<ID>`; short plan codes
become `<PROJECT-ID>`; code names (functions, flags, config keys) become
`<SYMBOL>`; file paths `<PATH>`; URLs `<URL>`; remaining quantities
`<NUM>`. Generic technical words and places stay.

## Changes from v0

- Names are hyphenated, and two are shorter: `locate` (was
  `locate_artefact`) and `status-latest` (was `status_latest_wins`).
- Multi-label is liberal: add every template whose plan would help.
- `keyword-lookup` is no longer only a bare keyword string: it is the plan
  for a topical question that no intent template covers.
- `recent-activity` no longer needs the absence of a topic: activity inside
  a stated or recent window counts.
- `prior-decision` also covers plans, settings, and findings.
- `locate` also covers scripts, results folders, config keys and settings.
- `exact-identifier` covers any ID or plan code the question looks things up
  by, not only an ID that is the whole key; file names no longer count.
- `time_window` is an object with `explicit`; vague words are windows.
- New `compound` flag.
