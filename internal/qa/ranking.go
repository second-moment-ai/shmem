package qa

import (
	"fmt"
	"math"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/warn"
)

// The model-free ranking stages Ask runs between recall and the reader,
// each on by default and each turned off (or changed) by its own
// environment variable. In a retrieval study on labelled questions over
// real coding-agent stores, measured with the others on, they added
// essential-fact recall as follows: identifier links +2.5 points, the
// recency prior +1.6 (on questions about recent work), the reranker +0.9
// (on one store), repeat folding +0.2. The identifier-link stage's
// same-session links are on by default too (span 10; they added 3.8
// points of evidence recall on LoCoMo); its parent links are off.
const (
	// RecencyPriorEnv: a half-life ("6h"), or off.
	RecencyPriorEnv = "SHMEM_QA_RECENCY_PRIOR"
	// RerankEnv: n:bm25:prior_scale:length (ParseRerank), or off.
	RerankEnv = "SHMEM_QA_RERANK"
	// IdentLinksEnv: seeds:max_df:alpha:cap (ParseIdentLinks), on (the
	// default values), or off (the default).
	IdentLinksEnv = "SHMEM_QA_IDENT_LINKS"
	// SessionLinksEnv: the span of the identifier-link stage's
	// same-session links (ParseSessionSpan, 10 by default), or off (or
	// 0). They run whether IdentLinksEnv is on or off.
	SessionLinksEnv = "SHMEM_QA_SESSION_LINKS"
	// ParentLinksEnv: on or off (the default), the identifier-link
	// stage's links to a seed's parent and children in its session's
	// message tree. They run whether IdentLinksEnv is on or off.
	ParentLinksEnv = "SHMEM_QA_PARENT_LINKS"
	// FoldRepeatsEnv: on or off.
	FoldRepeatsEnv = "SHMEM_QA_FOLD_REPEATS"
)

// settingOff is the value that turns a ranking stage off.
const settingOff = "off"

// Defaults, at the values the study measured.
var (
	defaultRecencyHalfLife = 6 * time.Hour
	defaultRerank          = Rerank{N: 300, BM25: 0.5, PriorScale: 150, Len: 0.25}
	defaultIdentLinks      = IdentLinks{Seeds: 20, MaxDF: 20, Alpha: 0.25, Cap: 20}
	// defaultSessionSpan is the same-session link span when
	// SHMEM_QA_SESSION_LINKS is unset or on.
	defaultSessionSpan = 10
)

// Ranking is the set of ranking stages Ask applies; a nil field (or false)
// is a stage turned off.
type Ranking struct {
	// RecencyHalfLife lifts newer facts in recall for a question about
	// recent work (DetectRecentWork): a fact's score is multiplied by
	// 1 + 2^(-age/half-life), ages measured from the question's time.
	// 0 is off.
	RecencyHalfLife time.Duration
	Rerank          *Rerank
	IdentLinks      *IdentLinks
	// FoldRepeats folds exact repeats captured within minutes of each
	// other (see foldRepeats) before the budget fills.
	FoldRepeats bool
}

// rankingFromEnv reads the ranking stages from the environment. An
// invalid value warns and keeps that stage's default.
func rankingFromEnv() Ranking {
	r := Ranking{
		RecencyHalfLife: defaultRecencyHalfLife,
		FoldRepeats:     true,
	}
	if v := strings.TrimSpace(os.Getenv(RecencyPriorEnv)); v != "" {
		if strings.EqualFold(v, settingOff) {
			r.RecencyHalfLife = 0
		} else if h, err := time.ParseDuration(v); err == nil && h > 0 {
			r.RecencyHalfLife = h
		} else {
			warn.Warnf("config", "%s=%q is not a positive duration or off; using %s", RecencyPriorEnv, v, defaultRecencyHalfLife)
		}
	}
	rr, err := ParseRerank(os.Getenv(RerankEnv))
	if err != nil {
		d := defaultRerank
		warn.Warnf("config", "%s is invalid (%v); using the default %s", RerankEnv, err, &d)
		rr = &d
	}
	r.Rerank = rr
	il, err := ParseIdentLinks(os.Getenv(IdentLinksEnv))
	if err != nil {
		warn.Warnf("config", "%s is invalid (%v); using the default off", IdentLinksEnv, err)
		il = nil
	}
	// The session and parent links run in the identifier-link stage.
	// With SHMEM_QA_IDENT_LINKS=off they still run, unless they are off
	// too; an invalid value warns whatever SHMEM_QA_IDENT_LINKS says.
	span, err := ParseSessionSpan(os.Getenv(SessionLinksEnv))
	if err != nil {
		warn.Warnf("config", "%s is invalid (%v); using the default %d", SessionLinksEnv, err, defaultSessionSpan)
		span = defaultSessionSpan
	}
	parents := onOffFromEnv(ParentLinksEnv, false)
	if il == nil && (span > 0 || parents) {
		// Identifier links off, session or parent links on: run the
		// stage at its defaults with no identifier links.
		d := defaultIdentLinks
		d.NoIdents = true
		il = &d
	}
	if il != nil {
		il.Span = span
		il.Parents = parents
	}
	r.IdentLinks = il
	r.FoldRepeats = onOffFromEnv(FoldRepeatsEnv, true)
	return r
}

// onOffFromEnv reads an on/off setting; unset, or an invalid value (which
// warns), gives def.
func onOffFromEnv(name string, def bool) bool {
	switch v := strings.ToLower(strings.TrimSpace(os.Getenv(name))); v {
	case "":
		return def
	case "on":
		return true
	case settingOff:
		return false
	default:
		warn.Warnf("config", "%s=%q is not on or off; leaving it %s", name, v, onOffString(def))
		return def
	}
}

// onOffString gives an on/off setting's value.
func onOffString(b bool) string {
	if b {
		return "on"
	}
	return settingOff
}

// String gives the settings in the environment variables' syntax, for
// SHMEM_VERBOSE.
func (r Ranking) String() string {
	recency := settingOff
	if r.RecencyHalfLife > 0 {
		recency = r.RecencyHalfLife.String()
	}
	span, parents := 0, false
	if r.IdentLinks != nil {
		span, parents = r.IdentLinks.Span, r.IdentLinks.Parents
	}
	return fmt.Sprintf("recency_prior=%s rerank=%s ident_links=%s session_links=%s parent_links=%s fold_repeats=%s",
		recency, r.Rerank, r.IdentLinks, spanString(span), onOffString(parents), onOffString(r.FoldRepeats))
}

// spanString gives a session span in ParseSessionSpan's syntax.
func spanString(span int) string {
	if span <= 0 {
		return settingOff
	}
	return strconv.Itoa(span)
}

// recentWorkCue is the phrase DetectRecentWork looks for: a question that
// asks what was done last, rather than about a named topic ("what was the
// last thing we worked on?"). In the study, wider cues ("worked on",
// "last thing") caught no recent-work question this one missed.
var recentWorkCue = regexp.MustCompile(`(?i)\bwhat was the last\b`)

// DetectRecentWork reports whether question asks about the most recent
// work, the questions the recency prior applies to.
func DetectRecentWork(question string) bool {
	return recentWorkCue.MatchString(question)
}

// parseFields splits an "a:b:c" setting into exactly n numbers.
func parseFields(v string, n int) ([]float64, error) {
	parts := strings.Split(v, ":")
	if len(parts) != n {
		return nil, fmt.Errorf("want %d colon-separated numbers", n)
	}
	out := make([]float64, n)
	for i, p := range parts {
		x, err := strconv.ParseFloat(strings.TrimSpace(p), 64)
		if err != nil || x < 0 || math.IsNaN(x) || math.IsInf(x, 0) {
			return nil, fmt.Errorf("%q is not a number >= 0", p)
		}
		out[i] = x
	}
	return out, nil
}

// With every stage that reads the ranking index off, the store's
// background paths leave the old facts unindexed (store.SetRankIndexWanted);
// registered here, where the settings live, since store cannot import qa.
// Every binary that answers questions links this package.
func init() { store.SetRankIndexWanted(RankingIndexUsed) }

// RankingIndexUsed reports whether any ranking stage that reads the
// store's ranking index (the reranker's word counts, identifier links) is
// on. An invalid setting keeps its stage's default: on for the reranker,
// off for identifier links.
func RankingIndexUsed() bool {
	rr, err := ParseRerank(os.Getenv(RerankEnv))
	if err != nil || rr != nil {
		return true
	}
	il, err := ParseIdentLinks(os.Getenv(IdentLinksEnv))
	return err == nil && il != nil
}
