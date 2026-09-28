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
	QuestionDefault         QuestionType = "default"
)

var temporalPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)\bwhen did\b`),
	regexp.MustCompile(`(?i)\bwhat date\b`),
	regexp.MustCompile(`(?i)\bwhat day\b`),
	regexp.MustCompile(`(?i)\bwhat time\b`),
	regexp.MustCompile(`(?i)\bhow long ago\b`),
	regexp.MustCompile(`(?i)\bhow (?:many|much) (?:days|weeks|months|years|hours|time)\b`),
	regexp.MustCompile(`(?i)\b(?:before|after) (?:did|was|were|has|had|I|we|the)\b`),
	regexp.MustCompile(`(?i)\bfirst time\b`),
	regexp.MustCompile(`(?i)\blast time\b`),
	regexp.MustCompile(`(?i)\bearliest\b`),
	regexp.MustCompile(`(?i)\bmost recent(?:ly)?\b`),
	regexp.MustCompile(`(?i)\bwhat (?:order|sequence)\b`),
	regexp.MustCompile(`(?i)\bchronological\b`),
}

var aggregativePatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)\bhow many\b`),
	regexp.MustCompile(`(?i)\blist all\b`),
	regexp.MustCompile(`(?i)\bname all\b`),
	regexp.MustCompile(`(?i)\bhow often\b`),
	regexp.MustCompile(`(?i)\bcount\b`),
	regexp.MustCompile(`(?i)\bevery\s+(?:time|instance|occasion)\b`),
	regexp.MustCompile(`(?i)\ball\s+(?:the|of the)\s+(?:times|things|items|places|books|movies|restaurants)\b`),
	regexp.MustCompile(`(?i)\bin total\b`),
	regexp.MustCompile(`(?i)\bhow many (?:different|unique|distinct)\b`),
	// Plural-noun "What X" questions require aggregation across sessions.
	regexp.MustCompile(`(?i)^what (?:\w+ )*(?:activities|books|items|events|cities|countries|sports|things|types|symbols|pets|hobbies|martial arts|brands|collectibles?|paintings?|gifts?|places|movies?|restaurants?|songs?|instruments?|classes|subjects|recipes|projects|scripts?|screenplays?)\b`),
	// "What has X done/bought/read/..." — enumerative questions
	regexp.MustCompile(`(?i)^what (?:\w+ ){0,4}has \w+ (?:done|made|bought|read|visited|seen|attended|painted|written|adopted|tried|played|watched|cooked|created|built|planted|sold|collected)\b`),
	// "Which of X's Y were Z" patterns
	regexp.MustCompile(`(?i)^which (?:of )?\w+'s\b`),
}

var knowledgeUpdatePatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)\bcurrent(?:ly)?\b`),
	regexp.MustCompile(`(?i)\blatest\b`),
	regexp.MustCompile(`(?i)\bstill (?:live|work|use|have|go|do|play|study)\b`),
	regexp.MustCompile(`(?i)\bthese days\b`),
	regexp.MustCompile(`(?i)\bright now\b`),
	regexp.MustCompile(`(?i)\bas of (?:now|today)\b`),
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

// Matches "how many days/weeks/months/years/hours" — temporal, not aggregative.
var howManyTimeRe = regexp.MustCompile(`(?i)\bhow many (?:days|weeks|months|years|hours)\b`)

// ClassifyQuestion classifies a question into a type for prompt selection.
// Priority: aggregative (with temporal exception) > temporal > preference > knowledge-update > default.
// Preference is checked before knowledge-update because KU patterns (e.g., "current") frequently
// false-positive on preference questions like "complement my current setup".
func ClassifyQuestion(question string) QuestionType {
	// Check aggregative first
	for _, p := range aggregativePatterns {
		if p.MatchString(question) {
			// But "how many days/weeks/months" is temporal
			if howManyTimeRe.MatchString(question) {
				return QuestionTemporal
			}
			return QuestionAggregative
		}
	}

	for _, p := range temporalPatterns {
		if p.MatchString(question) {
			return QuestionTemporal
		}
	}

	for _, p := range preferencePatterns {
		if p.MatchString(question) {
			return QuestionPreference
		}
	}

	for _, p := range knowledgeUpdatePatterns {
		if p.MatchString(question) {
			return QuestionKnowledgeUpdate
		}
	}

	return QuestionDefault
}
