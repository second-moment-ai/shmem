> Superseded by `GUIDELINE.md` (v1). Kept so that `labels_v0.jsonl` and
> `labels_v0_relabel60.jsonl`, made under it, can be read and diffed.

# Template labelling guideline

Each sampled question gets `templates` (a list of zero or more of the eight
names below) and `time_window` (a phrase or null). Read the question as an
agent or user would type it to `shmem ask`. Judge by what the question asks
for, not by what the benchmark's category says it tests or by the answer.

The templates describe how people use agent memory. Benchmark questions are
expected to match few of them. An empty list is a normal label: do not
stretch a definition to make a question fit, and do not pick one winner
when several fit.

## Templates

1. `recent_activity` — asks what was done or what happened lately, or in a
   stated period, without a specific topic to look up.
   Fits: "Where did we leave off?", "What happened in the repo last week?",
   "What did I work on yesterday?".
   Not: "What did I buy last week?" (a topic: purchases), "When did I start
   the course?".
2. `keyword_lookup` — the input is not a question but a bare string of
   keywords or a topic phrase. Fits: "redis eviction policy",
   "onboarding checklist". Not: any full question, however short. An
   imperative that names a task ("Summarize our talk about X", "List the
   cities I visited") is a request, not a keyword string.
3. `prior_decision` — asks whether or what was decided, agreed, chosen, or
   ruled about something. Fits: "Did we decide to drop the cache?", "What
   was agreed about the release date?", "Which framework did we settle on?".
   Not: "What did I buy?" (a choice in everyday life is not a decision
   record unless the question frames it as deciding or settling).
4. `procedure` — asks how to do something: steps, commands, a how-to.
   Fits: "How do I rotate the signing key?", "What are the steps to deploy
   staging?", "How did you suggest I set up the cache?" (recall of a
   method), "Any tips for getting the stain out?" (a concrete task).
   Not: "How did you feel about...", "How long...", "How many...", requests
   for an item or place ("Which drill should I buy?"), or soft advice on a
   goal with no task to perform ("Any ideas for staying motivated?").
5. `locate_artefact` — asks where something lives: a file, path, URL,
   document, ID. Fits: "Where is the deploy script?", "What's the link to
   the design doc?". Not: physical places ("Where did I go on holiday?").
6. `status_latest_wins` — asks for the current state of something whose
   answer changes over time, so the newest fact should win. Fits: "What is
   the status of the migration?", "What is my current plan?", "How many
   do I have now?". Needs a present-tense "current/now/still/latest"
   reading, explicit or clearly implied ("Where do I live?" implies now; "What
   is my record?" implies latest; "as of <date>" asks for the latest value
   at that date). Present-tense questions about holdings, counts, settings,
   schedules and habits ("How many bikes do I own?", "What time is my
   class?", "How often do I run?") count; stable traits and favourites
   ("What breed is my dog?", "What is my favourite film?") do not. Not:
   questions fixed in the past ("What did I order in March?").
7. `by_person` — asks about what a named person, or the asker ("I", "my",
   "me"), did, said, owns, or prefers, so filtering by author or person
   would help. Fits: "What did Priya say about the API?", "What language do
   I prefer?". Not: questions about the assistant ("What did you
   recommend?") unless a person is also the subject; not questions about a
   thing with no person in them.
8. `exact_identifier` — the input is, or hinges on, an exact identifier
   matched literally: a ticket ID, decision ID, hash, version string.
   Fits: "What changed in v2.4.1?", "Status of PROJ-212?". Not: product
   names or ordinary proper nouns; a version string mentioned in passing
   only counts if the answer hinges on matching it.

## Tie rules

- Multiple labels are allowed and expected when the parts are
  independent: "What is my current plan?" is `status_latest_wins` and
  `by_person`.
- `by_person`: in a two-person conversation benchmark the named speaker is
  a person; label it when the question is about what that person did,
  said, owns, feels, or prefers. In first-person benchmarks, "I/my/me"
  questions are `by_person`. A question about "we" or about the assistant's
  own replies only ("What did you suggest for X?") is not, unless the
  question is about the asker's own project or thing ("What did you suggest
  for my app's retries?" counts). A request for advice that should use the
  asker's own facts ("What should I cook for me tonight?") counts. "I" used
  only as framing ("I'm back to our chat about X; what did you say about
  Y?") does not.
- `status_latest_wins` versus a past fact: label it only when the question
  wants the present or newest value. "How many times have I..." up to now
  is a count, not a state; do not label it unless it says "now" or
  "currently". Knowledge-update style "What is my current X?" counts.
- `recent_activity` needs both a period or recency and the absence of a
  topic. A period plus a topic ("What did I cook last weekend?") is not
  `recent_activity`; its window is still recorded in `time_window`.
- `exact_identifier` and `keyword_lookup` are about the form of the input;
  label them only when the form is present in the text.

## time_window

Copy the phrase in the question that states a time span or point, as
written: "last week", "in March 2023", "between May and July", "two weeks
ago", "on Tuesday", "this year". Use null when the question states none.
Questions that ask *for* a time ("When did...?", "How many days between
A and B?") have no window unless they also state one. Relative words that
order events but do not name a span ("first", "before", "after X") are
not windows. A future period that does not scope what is remembered
("for dinner this weekend", "later today", "for next year") is not a
window. When there are two, copy the shortest span that contains both
(e.g. "between the two trips" is not a window, but "between March and May"
is).
