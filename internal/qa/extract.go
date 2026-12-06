package qa

import (
	"regexp"
	"strings"
)

// ExtractAnswer extracts the actual answer from an LLM response.
// Handles CoT reasoning, numbered lists, preamble, and common prefixes.
func ExtractAnswer(response string, questionType QuestionType) string {
	if response == "" {
		return ""
	}

	switch questionType {
	case QuestionPreference:
		return extractPreference(response)
	case QuestionTemporal, QuestionAggregative:
		return extractCoT(response)
	default:
		return extractDefault(response)
	}
}

var prefStartRe = regexp.MustCompile(`(?i)(The user would prefer.*)`)
var step2Re = regexp.MustCompile(`(?i)(?:Step 2|Preference statement|Based on these details)[\s:.\-]*(.*)`)

func extractPreference(response string) string {
	if m := prefStartRe.FindStringSubmatch(response); m != nil {
		return cleanAnswer(strings.TrimSpace(m[1]))
	}
	if m := step2Re.FindStringSubmatch(response); m != nil {
		return cleanAnswer(strings.TrimSpace(m[1]))
	}
	return cleanAnswer(strings.TrimSpace(response))
}

var trailingNotesRe = regexp.MustCompile(`(?is)\n\s*\(?(?:Note|However|Caveat|N\.B\.|Important|Alternatively|Though|That said)[:\s)].*$`)
var trailingBreakdownRe = regexp.MustCompile(`(?i)\n\s*(?:Breakdown|This (?:consists|breaks down|includes)|Details|Specifically)[:\s]*$`)
var answerMarkerRe = regexp.MustCompile(`(?im)(?:final answer|(?:^|\n)\s*answer|(?:^|\n)\s*total|in (?:total|summary))[\s:]+(.+)`)
var noteStartRe = regexp.MustCompile(`(?i)^(?:Note|However|Caveat)`)
var numberedLineRe = regexp.MustCompile(`^\d+[.)]\s`)

func extractCoT(response string) string {
	cleaned := strings.TrimSpace(response)
	cleaned = trailingNotesRe.ReplaceAllString(cleaned, "")
	cleaned = trailingBreakdownRe.ReplaceAllString(strings.TrimSpace(cleaned), "")

	if m := answerMarkerRe.FindStringSubmatchIndex(cleaned); m != nil {
		answer := strings.TrimSpace(cleaned[m[2]:m[3]])
		remaining := strings.TrimSpace(cleaned[m[1]:])
		for _, line := range strings.Split(remaining, "\n") {
			line = strings.TrimSpace(line)
			if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "Step") || strings.HasPrefix(line, "---") {
				break
			}
			if noteStartRe.MatchString(line) {
				break
			}
			answer += " " + line
		}
		return cleanAnswer(strings.TrimSpace(answer))
	}

	// Fallback: check for numbered list or take last line
	lines := filterLines(cleaned)
	if len(lines) == 0 {
		return cleanAnswer(strings.TrimSpace(cleaned))
	}

	numbered := extractTrailingNumberedList(lines)
	if len(numbered) >= 2 {
		return cleanAnswer(strings.Join(numbered, " "))
	}

	return cleanAnswer(lines[len(lines)-1])
}

func extractDefault(response string) string {
	answer := strings.TrimSpace(response)
	lines := filterLines(answer)
	if len(lines) == 0 {
		return cleanAnswer(answer)
	}

	// Check for numbered list
	var numbered []string
	for _, line := range lines {
		if numberedLineRe.MatchString(line) {
			numbered = append(numbered, line)
		} else if len(numbered) > 0 {
			break
		} else if strings.HasSuffix(line, ":") {
			continue // Skip preamble
		} else {
			break
		}
	}
	if len(numbered) >= 2 {
		return cleanAnswer(strings.Join(numbered, " "))
	}

	// Skip preamble lines ending with ':'
	for _, line := range lines {
		if !strings.HasSuffix(line, ":") {
			return cleanAnswer(line)
		}
	}
	return cleanAnswer(lines[0])
}

// ExtractAnswerBullets is ExtractAnswer except under the default rule
// (every type but preference, temporal and aggregative): when the answer
// opens with a bullet list ("- ", "* " or "• " items, after any preamble
// lines ending in ':'), the whole reply is kept, flattened to one line, as
// a numbered list's items are. The default rule keeps only the first line,
// which for a bullet list is its first item, and drops any total or summary
// line after the list. Other replies extract as ExtractAnswer does.
// Experiment.Extract "bullets" selects it; production does not.
func ExtractAnswerBullets(response string, questionType QuestionType) string {
	switch questionType {
	case QuestionPreference, QuestionTemporal, QuestionAggregative:
		return ExtractAnswer(response, questionType)
	}
	if opensWithBulletList(response) {
		return cleanAnswer(strings.Join(filterLines(strings.TrimSpace(response)), " "))
	}
	return ExtractAnswer(response, questionType)
}

var bulletLineRe = regexp.MustCompile(`^(?:[-*•])\s`)

// opensWithBulletList reports whether the first answer line, after
// extractDefault's preamble lines (ending in ':'), is a bullet item.
func opensWithBulletList(response string) bool {
	for _, line := range filterLines(strings.TrimSpace(response)) {
		if strings.HasSuffix(line, ":") {
			continue
		}
		return bulletLineRe.MatchString(line)
	}
	return false
}

func cleanAnswer(answer string) string {
	prefixes := []string{
		"The answer is ", "Answer: ", "Based on the context, ",
		"Therefore, ", "So, ", "Thus, ", "Based on the conversation, ",
		"Based on the conversation context, ",
	}
	for _, prefix := range prefixes {
		lower := strings.ToLower(answer)
		lowerPrefix := strings.ToLower(prefix)
		if strings.HasPrefix(lower, lowerPrefix) {
			answer = answer[len(prefix):]
		}
	}
	answer = strings.ReplaceAll(answer, "**", "")
	answer = strings.ReplaceAll(answer, "*", "")
	return strings.TrimSpace(answer)
}

// filterLines returns non-empty, non-heading, non-divider lines.
func filterLines(text string) []string {
	var result []string
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line != "" && !strings.HasPrefix(line, "#") && !strings.HasPrefix(line, "---") {
			result = append(result, line)
		}
	}
	return result
}

// extractTrailingNumberedList walks lines in reverse to find a trailing numbered list.
func extractTrailingNumberedList(lines []string) []string {
	var numbered []string
	for i := len(lines) - 1; i >= 0; i-- {
		if numberedLineRe.MatchString(lines[i]) {
			numbered = append([]string{lines[i]}, numbered...)
		} else if len(numbered) > 0 {
			break
		}
	}
	return numbered
}
