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

// classifierSet is one set of the pattern lists ClassifyQuestion reads.
// productionClassifier is the default; Experiment.RegexSet can pick another.
type classifierSet struct {
	self, aggregative, temporal, preference, knowledgeUpdate []*regexp.Regexp
}

var productionClassifier = classifierSet{
	self:            selfPatterns,
	aggregative:     aggregativePatterns,
	temporal:        temporalPatterns,
	preference:      preferencePatterns,
	knowledgeUpdate: knowledgeUpdatePatterns,
}

// ClassifyQuestion classifies a question into a type for prompt selection.
// Priority: self > aggregative (with temporal exception) > temporal > preference > knowledge-update > default.
// Self is checked first so "how much do you know about me" is a self-question, not an aggregative one.
// Preference is checked before knowledge-update because KU patterns (e.g., "current") frequently
// false-positive on preference questions like "complement my current setup".
func ClassifyQuestion(question string) QuestionType {
	return classifyWith(productionClassifier, question)
}

// classifyWith is ClassifyQuestion over the pattern lists in cs.
func classifyWith(cs classifierSet, question string) QuestionType {
	for _, p := range cs.self {
		if p.MatchString(question) {
			return QuestionSelf
		}
	}

	// Check aggregative first
	for _, p := range cs.aggregative {
		if p.MatchString(question) {
			// But "how many days/weeks/months" is temporal
			if howManyTimeRe.MatchString(question) {
				return QuestionTemporal
			}
			return QuestionAggregative
		}
	}

	for _, p := range cs.temporal {
		if p.MatchString(question) {
			return QuestionTemporal
		}
	}

	for _, p := range cs.preference {
		if p.MatchString(question) {
			return QuestionPreference
		}
	}

	for _, p := range cs.knowledgeUpdate {
		if p.MatchString(question) {
			return QuestionKnowledgeUpdate
		}
	}

	return QuestionDefault
}

// ClassifyTrace says why ClassifyQuestion chose a type: the pattern list
// that decided it ("self", "aggregative", "temporal", "preference",
// "knowledge-update"; "" for the default), the pattern's index in that list
// and its source, and the text it matched. HowManyTime reports an
// aggregative match turned temporal by the "how many days/weeks/..." rule.
type ClassifyTrace struct {
	Type         QuestionType `json:"type"`
	List         string       `json:"list,omitempty"`
	PatternIndex int          `json:"pattern_index"`
	Pattern      string       `json:"pattern,omitempty"`
	Matched      string       `json:"matched,omitempty"`
	HowManyTime  bool         `json:"how_many_time,omitempty"`
}

// explainClassify mirrors ClassifyQuestion's priority order exactly and
// reports which pattern decided. Its Type always equals ClassifyQuestion's
// (a test holds them together).
func explainClassify(question string) ClassifyTrace {
	return explainClassifyWith(productionClassifier, question)
}

// explainClassifyWith is explainClassify over the pattern lists in cs; its
// Type always equals classifyWith(cs, question). PatternIndex is the index
// in cs's list, not in the production list.
func explainClassifyWith(cs classifierSet, question string) ClassifyTrace {
	lists := []struct {
		name     string
		qt       QuestionType
		patterns []*regexp.Regexp
	}{
		{"self", QuestionSelf, cs.self},
		{"aggregative", QuestionAggregative, cs.aggregative},
		{"temporal", QuestionTemporal, cs.temporal},
		{"preference", QuestionPreference, cs.preference},
		{"knowledge-update", QuestionKnowledgeUpdate, cs.knowledgeUpdate},
	}
	for _, l := range lists {
		for i, p := range l.patterns {
			if !p.MatchString(question) {
				continue
			}
			ct := ClassifyTrace{Type: l.qt, List: l.name, PatternIndex: i, Pattern: p.String(), Matched: p.FindString(question)}
			if l.qt == QuestionAggregative && howManyTimeRe.MatchString(question) {
				ct.Type = QuestionTemporal
				ct.HowManyTime = true
			}
			return ct
		}
	}
	return ClassifyTrace{Type: QuestionDefault, PatternIndex: -1}
}
