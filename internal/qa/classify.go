// Package qa provides a grounded QA pipeline for shmem.
//
// It combines retrieval from MemoryDB with prompting and answer
// extraction. This is the RAG pipeline that powers ask_memory.
package qa

import "regexp"

// QuestionType records how Ask handled a question. Every question is
// QuestionDefault except a question about the asker, which is QuestionSelf.
type QuestionType string

const (
	QuestionSelf    QuestionType = "self"
	QuestionDefault QuestionType = "default"
)

// selfPatterns match questions about the asker ("what do you know about
// me?", "who am I?"). They share no keywords with the asker's own facts, so
// Ask retrieves those by author instead of relying on keyword ranking.
var selfPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)\bwho am i\b`),
	regexp.MustCompile(`(?i)\b(?:know|remember|tell me|learned) about (?:me|myself)\b`),
}

// ClassifyQuestion returns QuestionSelf for a question about the asker and
// QuestionDefault for everything else. A self question differs only in that
// Ask also samples the asker's own facts; budget, prompt and read-time
// weights are the same for both.
func ClassifyQuestion(question string) QuestionType {
	for _, p := range selfPatterns {
		if p.MatchString(question) {
			return QuestionSelf
		}
	}
	return QuestionDefault
}
