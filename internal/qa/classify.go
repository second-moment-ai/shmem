// Package qa provides a grounded QA pipeline for shmem.
//
// It combines retrieval from MemoryDB with type-aware prompting and
// answer extraction. This is the RAG pipeline that powers ask_memory.
package qa

import "regexp"

// QuestionType identifies the kind of question for prompt selection.
type QuestionType string

const (
	QuestionTemporal        QuestionType = "temporal"
	QuestionAggregative     QuestionType = "aggregative"
	QuestionKnowledgeUpdate QuestionType = "knowledge-update"
	QuestionPreference      QuestionType = "preference"
	QuestionSelf            QuestionType = "self"
	QuestionDefault         QuestionType = "default"
)

// selfPatterns match questions about the asker ("what do you know about
// me?", "who am I?"). They share no keywords with the asker's own facts, so
// Ask retrieves those by author instead of relying on keyword ranking.
var selfPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)\bwho am i\b`),
	regexp.MustCompile(`(?i)\b(?:know|remember|tell me|learned) about (?:me|myself)\b`),
}

// Each pattern list below is matched in the order ClassifyQuestion
// documents. Lists suffixed "Strong" carry cues specific enough to win over
// the broader lists that follow them.

// recallDefaultPatterns mark a question asking to recall one earlier
// exchange ("remind me what you said about ..."). Those are single-lookup
// questions whatever else they contain ("how many subjects were in the
// study"), so they go to the default prompt before the counting cues fire.
var recallDefaultPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)\b(?:our|the|that) (?:previous|last|earlier|past) (?:conversation|chat|discussion|session)\b`),
	regexp.MustCompile(`(?i)\bremind me\b`),
	regexp.MustCompile(`(?i)\b(?:we|you) (?:talked|discussed|chatted|spoke) about\b`),
	regexp.MustCompile(`(?i)\byou (?:told|gave|recommended|suggested|mentioned)\b`),
}

// temporalStrongPatterns anchor a question to a point or an order in time:
// a relative date ("two weeks ago", "last Saturday"), a "which came first"
// comparison, or an explicit ordering request. They win over the counting
// and update cues ("how many ... before the 5K" asks about time).
var temporalStrongPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)^\s*when\b`),
	regexp.MustCompile(`(?i)\bwhen did\b`),
	regexp.MustCompile(`(?i)\bhow long ago\b`),
	regexp.MustCompile(`(?i)\b(?:\d+|a|an|one|two|three|four|five|six|seven|eight|nine|ten|a few|a couple of|several) (?:days?|weeks?|months?|years?) ago\b`),
	regexp.MustCompile(`(?i)\b(?:last|this past|on the) (?:monday|tuesday|wednesday|thursday|friday|saturday|sunday)\b`),
	regexp.MustCompile(`(?i)\bon (?:valentine'?s|christmas|new year'?s|thanksgiving|halloween|easter|mother'?s|father'?s)(?: day| eve)?\b`),
	regexp.MustCompile(`(?i)\bfirst\b[^?]*\bor\b`),        // "which did I get first, X or Y"
	regexp.MustCompile(`(?i)\b(?:\w+ )?first,? second\b`), // "who graduated first, second and third"
	regexp.MustCompile(`(?i)\b(?:happened|came|did \w+ \w+) first\b`),
	regexp.MustCompile(`(?i)\bmost recently\b[^?]*\bor\b`), // "which did I use most recently, X or Y"
	regexp.MustCompile(`(?i)\bhow long\b[^?]*\bbefore\b`),
	regexp.MustCompile(`(?i)\bfrom first to last\b`),
	regexp.MustCompile(`(?i)\b(?:the|what|which|in what|in which) (?:order|sequence)\b`),
	regexp.MustCompile(`(?i)\bchronological\b`),
	regexp.MustCompile(`(?i)\bstarting from the (?:earliest|latest|first)\b`),
	regexp.MustCompile(`(?i)\bwhat (?:was|is) the date\b`),
	regexp.MustCompile(`(?i)\bthe date on which\b`),
	regexp.MustCompile(`(?i)\bhow (?:many|much) (?:days|weeks|months|years|hours|time)\b[^?]*\b(?:ago|between|since|before|after|passed|elapsed|until|apart|had passed)\b`),
}

// aggregativeStrongPatterns ask for arithmetic over several remembered
// values: a total, a sum, an average, a difference, a percentage, or a
// comparison of two amounts. These win over preference ("discount on the
// book from my favorite author") and update ("my current role") cues.
var aggregativeStrongPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)\bin total\b`),
	regexp.MustCompile(`(?i)\btotal\b`),
	regexp.MustCompile(`(?i)\bcombined\b`),
	regexp.MustCompile(`(?i)\baltogether\b`),
	regexp.MustCompile(`(?i)\baverage\b`),
	regexp.MustCompile(`(?i)\bdifference\b`),
	regexp.MustCompile(`(?i)\bpercent(?:age)?\b`),
	regexp.MustCompile(`(?i)\bhow much (?:more|less|earlier|later|longer|shorter|faster|slower|older|younger|cheaper)\b`),
	regexp.MustCompile(`(?i)\bhow many (?:more|fewer|years older|years younger)\b`),
	regexp.MustCompile(`(?i)\bcompared (?:to|with)\b`),
	regexp.MustCompile(`(?i)\b(?:spend|spent|earn|earned|save|saved) the most\b`),
	regexp.MustCompile(`(?i)\blist all\b`),
	regexp.MustCompile(`(?i)\bname all\b`),
	regexp.MustCompile(`(?i)\bhow many (?:different|unique|distinct)\b`),
	// A count over a closed past period is a sum, not a running value.
	regexp.MustCompile(`(?i)\bhow many\b[^?]*\b(?:in the past|(?:in )?this year|last (?:week|month|year))\b`),
}

var aggregativePatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)\bhow many\b`),
	regexp.MustCompile(`(?i)\bhow much\b`),
	regexp.MustCompile(`(?i)\bhow often\b`),
	regexp.MustCompile(`(?i)\bcount\b`),
	regexp.MustCompile(`(?i)\bevery\s+(?:time|instance|occasion)\b`),
	regexp.MustCompile(`(?i)\ball\s+(?:the|of the)\s+(?:times|things|items|places|books|movies|restaurants)\b`),
	// Plural-noun "What X" questions require aggregation across sessions.
	regexp.MustCompile(`(?i)^what (?:\w+ )*(?:activities|books|items|events|cities|countries|sports|things|types|symbols|pets|hobbies|martial arts|brands|collectibles?|paintings?|gifts|places|movies|restaurants|songs|instruments|classes|subjects|recipes|projects|scripts|screenplays)\b`),
	// "What has X done/bought/read/..." — enumerative questions
	regexp.MustCompile(`(?i)^what (?:\w+ ){0,4}has \w+ (?:done|made|bought|read|visited|seen|attended|painted|written|adopted|tried|played|watched|cooked|created|built|planted|sold|collected)\b`),
	// "Which of X's Y were Z" patterns
	regexp.MustCompile(`(?i)^which (?:of )?\w+'s\b`),
}

// temporalPatterns are the weaker time cues: a time of day, a duration,
// "first/last time". They lose to every list above.
var temporalPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)\bwhat date\b`),
	regexp.MustCompile(`(?i)\bwhat day\b`),
	regexp.MustCompile(`(?i)\bwhat time\b`),
	regexp.MustCompile(`(?i)\bhow long did (?:it|i|we) take\b`),
	regexp.MustCompile(`(?i)\b(?:before|after) (?:did|was|were|has|had|I|we|the)\b`),
	regexp.MustCompile(`(?i)\bfirst time\b`),
	regexp.MustCompile(`(?i)\blast time\b`),
	regexp.MustCompile(`(?i)\bearliest\b`),
}

// knowledgeUpdatePatterns ask for the present value of something that
// changes: what is true now, a running tally ("so far", "since I started"),
// or the newest of several versions ("most recently", "previous").
var knowledgeUpdatePatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)\bcurrent(?:ly)?\b`),
	regexp.MustCompile(`(?i)\blatest\b`),
	regexp.MustCompile(`(?i)\bnow\b`),
	regexp.MustCompile(`(?i)\bstill\b`),
	regexp.MustCompile(`(?i)\bthese days\b`),
	regexp.MustCompile(`(?i)\bas of (?:now|today)\b`),
	regexp.MustCompile(`(?i)\bso far\b`),
	regexp.MustCompile(`(?i)\bsince (?:I|we|starting|joining|moving|getting)\b`),
	regexp.MustCompile(`(?i)\bmost(?:ly)? ?recent(?:ly)?\b`),
	regexp.MustCompile(`(?i)\bprevious(?:ly)?\b`),
	regexp.MustCompile(`(?i)\binitially\b`),
	regexp.MustCompile(`(?i)\bused to\b`),
	regexp.MustCompile(`(?i)\bany ?more\b`),
	regexp.MustCompile(`(?i)\b(?:switch|switched|change|changed|update|updated|increase|increased|decrease|decreased)\b`),
	regexp.MustCompile(`(?i)\bpersonal (?:best|record)\b`),
	regexp.MustCompile(`(?i)\bthe same\b`),
	// A running count in the present perfect: "how many X have I added".
	regexp.MustCompile(`(?i)\bhow many \w+(?: \w+){0,5} (?:have|has) (?:I|we)\b`),
	regexp.MustCompile(`(?i)\bhow many \w+(?: \w+){0,3} do (?:I|we) (?:have|own|lead|manage)\b`),
}

var preferencePatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)\bwhat (?:should|would|could) I\b`),
	regexp.MustCompile(`(?i)\brecommend\b`),
	regexp.MustCompile(`(?i)\bsuggest(?:ion)?s?\b`),
	regexp.MustCompile(`(?i)\bwhat.*\bprefer\b`),
	regexp.MustCompile(`(?i)\bfavorite\b`),
	regexp.MustCompile(`(?i)\bwhat.*\b(?:like|enjoy|love)\b.*\bfor\b`),
	regexp.MustCompile(`(?i)\bwhat gift\b`),
	regexp.MustCompile(`(?i)\bany (?:tips|advice|ideas|thoughts)\b`),
	regexp.MustCompile(`(?i)\bdo you (?:think|have any)\b`),
	regexp.MustCompile(`(?i)\bwhat do you think\b`),
	regexp.MustCompile(`(?i)\bany (?:\w+ )?recommendations\b`),
}

// ClassifyQuestion classifies a question into a type for prompt selection.
// Regex only, no LLM call. The first list that matches wins, in this order:
//
//  1. self: questions about the asker ("what do you know about me").
//  2. default, for recall of one earlier exchange ("remind me what you said").
//  3. temporal, strong cues: relative dates, "which came first", ordering.
//  4. aggregative, strong cues: totals, averages, differences, comparisons.
//  5. preference: recommendations and tastes. Before knowledge-update
//     because "complement my current setup" is a preference question.
//  6. knowledge-update: the present value of something that changed.
//     Before plain aggregative so "how many bikes do I currently own" and
//     "how many X have I added so far" read as a running value, not a sum.
//  7. aggregative: "how many/much", "how often", plural enumerations.
//  8. temporal, weak cues: times of day, durations, "first time".
//  9. default.
//
// Self is checked first so "how much do you know about me" is a
// self-question, not an aggregative one, and "what do I ..." questions that
// are not about the asker as a whole fall through to the content lists.
func ClassifyQuestion(question string) QuestionType {
	order := []struct {
		patterns []*regexp.Regexp
		qt       QuestionType
	}{
		{selfPatterns, QuestionSelf},
		{recallDefaultPatterns, QuestionDefault},
		{temporalStrongPatterns, QuestionTemporal},
		{aggregativeStrongPatterns, QuestionAggregative},
		{preferencePatterns, QuestionPreference},
		{knowledgeUpdatePatterns, QuestionKnowledgeUpdate},
		{aggregativePatterns, QuestionAggregative},
		{temporalPatterns, QuestionTemporal},
	}
	for _, o := range order {
		for _, p := range o.patterns {
			if p.MatchString(question) {
				return o.qt
			}
		}
	}
	return QuestionDefault
}
