package llm

import (
	"math"
	"regexp"
	"sort"
	"strings"
)

// Stopwords to filter during keyword extraction.
var stopwords = map[string]bool{
	"a": true, "an": true, "the": true, "is": true, "are": true,
	"was": true, "were": true, "be": true, "been": true, "being": true,
	"have": true, "has": true, "had": true, "do": true, "does": true,
	"did": true, "will": true, "would": true, "could": true, "should": true,
	"may": true, "might": true, "shall": true, "can": true,
	"i": true, "me": true, "my": true, "we": true, "our": true,
	"you": true, "your": true, "he": true, "she": true, "it": true,
	"they": true, "them": true, "their": true, "his": true, "her": true,
	"its": true, "us": true, "him": true,
	"in": true, "on": true, "at": true, "to": true, "for": true,
	"of": true, "with": true, "by": true, "from": true, "as": true,
	"into": true, "about": true, "between": true, "through": true,
	"and": true, "or": true, "but": true, "not": true, "so": true,
	"if": true, "then": true, "than": true, "that": true, "this": true,
	"what": true, "which": true, "who": true, "when": true, "where": true,
	"how": true, "why": true, "all": true, "each": true, "every": true,
	"both": true, "few": true, "more": true, "most": true, "some": true,
	"any": true, "no": true, "just": true, "also": true, "very": true,
	"too": true, "only": true, "own": true, "same": true, "other": true,
}

// Synonyms for keyword expansion in relevance scoring.
var synonyms = map[string][]string{
	"sibling": {"brother", "sister"},
	"brother": {"sibling", "sister"},
	"sister":  {"sibling", "brother"},
	"pet":     {"dog", "cat", "animal"},
	"dog":     {"pet", "animal", "puppy"},
	"cat":     {"pet", "animal", "kitten"},
	"food":    {"eat", "meal", "restaurant", "cook", "dish"},
	"eat":     {"food", "meal", "restaurant", "cook"},
	"color":   {"colour", "red", "blue", "green"},
	"colour":  {"color", "red", "blue", "green"},
	"work":    {"job", "career", "profession", "engineer", "working"},
	"job":     {"work", "career", "profession", "employ"},
	"live":    {"reside", "home", "house", "apartment", "move"},
	"home":    {"live", "house", "apartment", "reside"},
	"like":    {"enjoy", "love", "prefer", "favorite"},
	"enjoy":   {"like", "love", "prefer"},
	"hobby":   {"interest", "pastime", "activity"},
	"study":   {"learn", "school", "university", "college", "major"},
	"school":  {"study", "university", "college", "education"},
	"travel":  {"trip", "visit", "vacation", "journey"},
	"trip":    {"travel", "visit", "vacation"},
	"movie":   {"film", "cinema", "watch"},
	"film":    {"movie", "cinema", "watch"},
	"book":    {"read", "novel", "author"},
	"read":    {"book", "novel"},
	"music":   {"song", "band", "artist", "listen"},
	"song":    {"music", "band", "artist"},
}

var wordRe = regexp.MustCompile(`[a-zA-Z0-9_]+`)

// Stem applies simple English suffix stripping.
func Stem(word string) string {
	if len(word) <= 3 {
		return word
	}
	// Strip -ing
	if strings.HasSuffix(word, "ing") && len(word) > 5 {
		return word[:len(word)-3]
	}
	// Strip -ed
	if strings.HasSuffix(word, "ed") && len(word) > 4 {
		return word[:len(word)-2]
	}
	// Strip -s (but not -ss)
	if strings.HasSuffix(word, "s") && !strings.HasSuffix(word, "ss") && len(word) > 3 {
		return word[:len(word)-1]
	}
	return word
}

// FilterQueryTokens tokenizes text and drops stopwords and 1-char tokens,
// preserving order and deduplicating. It does NOT stem: the FTS5 index uses a
// porter tokenizer that stems both the stored content and the MATCH query, so
// pre-stemming here would double-stem and mismatch. Shares the canonical
// stopword list with ExtractKeywords so keyword semantics stay in one place.
func FilterQueryTokens(text string) []string {
	seen := make(map[string]bool)
	var out []string
	for _, w := range wordRe.FindAllString(strings.ToLower(text), -1) {
		if len(w) < 2 || stopwords[w] || seen[w] {
			continue
		}
		seen[w] = true
		out = append(out, w)
	}
	return out
}

// ExtractKeywords extracts stemmed, non-stopword keywords from text.
func ExtractKeywords(text string) map[string]bool {
	words := wordRe.FindAllString(strings.ToLower(text), -1)
	keywords := make(map[string]bool)
	for _, w := range words {
		if stopwords[w] {
			continue
		}
		stemmed := Stem(w)
		if len(stemmed) > 0 {
			keywords[stemmed] = true
		}
	}
	return keywords
}

// ScoreRelevanceSimple scores how relevant text is to a query using
// keyword overlap with synonym expansion. Returns 0.0-1.0.
func ScoreRelevanceSimple(query, text string) float64 {
	queryWords := wordRe.FindAllString(strings.ToLower(query), -1)
	if len(queryWords) == 0 {
		return 0
	}

	textLower := strings.ToLower(text)
	textKeywords := ExtractKeywords(text)

	totalMatches := 0.0
	for _, qw := range queryWords {
		if stopwords[qw] {
			continue
		}
		stemmed := Stem(qw)

		// Direct match
		if textKeywords[stemmed] {
			totalMatches++
			continue
		}

		// Synonym match
		matched := false
		if syns, ok := synonyms[qw]; ok {
			for _, syn := range syns {
				if textKeywords[Stem(syn)] {
					totalMatches += 0.5
					matched = true
					break
				}
			}
		}
		if matched {
			continue
		}

		// Substring match for long words
		if len(stemmed) >= 5 && strings.Contains(textLower, stemmed) {
			totalMatches += 0.7
		}
	}

	// Count non-stopword query words
	nonStop := 0
	for _, qw := range queryWords {
		if !stopwords[qw] {
			nonStop++
		}
	}
	if nonStop == 0 {
		return 0
	}

	score := totalMatches / float64(nonStop)
	if score > 1.0 {
		score = 1.0
	}
	return score
}

// ClusterByKeywords groups text indices by keyword similarity using IDF sorting
// and Jaccard boundary detection.
func ClusterByKeywords(texts []string, maxPerGroup, minPerGroup int) [][]int {
	if len(texts) == 0 {
		return nil
	}
	if len(texts) <= maxPerGroup {
		indices := make([]int, len(texts))
		for i := range indices {
			indices[i] = i
		}
		return [][]int{indices}
	}

	// Extract keywords for each text
	allKeywords := make([]map[string]bool, len(texts))
	df := make(map[string]int) // document frequency
	for i, text := range texts {
		kw := ExtractKeywords(text)
		allKeywords[i] = kw
		for k := range kw {
			df[k]++
		}
	}

	// Sort indices by their most distinctive keyword (highest IDF)
	n := float64(len(texts))
	type indexScore struct {
		idx   int
		score float64
		topKW string
	}
	scored := make([]indexScore, len(texts))
	for i, kw := range allKeywords {
		bestIDF := 0.0
		bestKW := ""
		for k := range kw {
			idf := math.Log(1 + n/float64(df[k]))
			if idf > bestIDF {
				bestIDF = idf
				bestKW = k
			}
		}
		scored[i] = indexScore{idx: i, score: bestIDF, topKW: bestKW}
	}
	sort.Slice(scored, func(i, j int) bool {
		if scored[i].topKW != scored[j].topKW {
			return scored[i].topKW < scored[j].topKW
		}
		return scored[i].score > scored[j].score
	})

	// Split into groups using Jaccard boundary detection
	var groups [][]int
	current := []int{scored[0].idx}

	for i := 1; i < len(scored); i++ {
		// Jaccard similarity between adjacent items
		prev := allKeywords[scored[i-1].idx]
		curr := allKeywords[scored[i].idx]
		sim := jaccard(prev, curr)

		if sim < 0.1 && len(current) >= minPerGroup {
			groups = append(groups, current)
			current = []int{scored[i].idx}
		} else {
			current = append(current, scored[i].idx)
			if len(current) >= maxPerGroup {
				groups = append(groups, current)
				current = nil
			}
		}
	}
	if len(current) > 0 {
		// Merge undersized last group with previous
		if len(current) < minPerGroup && len(groups) > 0 {
			groups[len(groups)-1] = append(groups[len(groups)-1], current...)
		} else {
			groups = append(groups, current)
		}
	}

	return groups
}

func jaccard(a, b map[string]bool) float64 {
	if len(a) == 0 && len(b) == 0 {
		return 1.0
	}
	intersection := 0
	for k := range a {
		if b[k] {
			intersection++
		}
	}
	union := len(a) + len(b) - intersection
	if union == 0 {
		return 0
	}
	return float64(intersection) / float64(union)
}
