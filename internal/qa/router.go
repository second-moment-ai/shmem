package qa

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/warn"
)

// A Router reads a question and decides how Ask handles it: the
// QuestionTarget. Every stage of Ask that depends on what kind of question
// it is reads the target, never the question type directly, so a router can
// change one stage without the others.
type Router interface {
	Route(question string) QuestionTarget
}

// ExtractRule is how Ask post-processes the reader's reply into
// Result.Answer.
type ExtractRule string

const (
	// ExtractByType is ExtractAnswer under QuestionTarget.ExtractType.
	ExtractByType ExtractRule = "by-type"
	// ExtractWhole is the whole reply, trimmed of surrounding space.
	ExtractWhole ExtractRule = "whole"
	// ExtractBulletsWhole is ExtractAnswerBullets under
	// QuestionTarget.ExtractType (Experiment.Extract "bullets").
	ExtractBulletsWhole ExtractRule = "bullets"
)

// QuestionTarget is a router's decision for one question, one field per
// stage of Ask that reads it:
//
//   - RetrievalType sets the fact budget (routeMaxFacts), the tool-output
//     demotion (buildDownweight), and Result.QuestionType.
//   - AskerSample puts a sample of the asker's own facts ahead of the
//     recalled ones (when the asker is known).
//   - TemporalOverride, when set, replaces the temporal hint Recall reads
//     from the question with TemporalHint ("" = not temporal).
//   - PromptType picks the reader prompt (BuildPrompt).
//   - Extract and ExtractType pick the answer post-processing.
//
// Router names the router that decided, for diagnostics. Templates lists
// the question templates the router matched; no router fills it yet.
type QuestionTarget struct {
	Router           string       `json:"router"`
	RetrievalType    QuestionType `json:"retrieval_type"`
	AskerSample      bool         `json:"asker_sample"`
	TemporalOverride bool         `json:"temporal_override,omitempty"`
	TemporalHint     string       `json:"temporal_hint,omitempty"`
	PromptType       QuestionType `json:"prompt_type"`
	Extract          ExtractRule  `json:"extract"`
	ExtractType      QuestionType `json:"extract_type"`
	Templates        []string     `json:"templates,omitempty"`
	// RecentWork marks a question about recent work (DetectRecentWork).
	// Only the Experiment.RecencyDetect router sets it; it gates
	// Experiment.Recency.
	RecentWork bool `json:"recent_work,omitempty"`

	// Classify and Embed record how the retrieval type was decided; Ask
	// copies them into AskTrace.Classify and AskTrace.EmbedClassify.
	Classify ClassifyTrace       `json:"-"`
	Embed    *EmbedClassifyTrace `json:"-"`
}

// targetForType is the target every stage of which follows the one type
// qt, as Ask behaved before routers: the type sets the budget, the
// demotion, the prompt and the extraction, and a self question samples the
// asker's facts.
func targetForType(router string, qt QuestionType) QuestionTarget {
	return QuestionTarget{
		Router:        router,
		RetrievalType: qt,
		AskerSample:   qt == QuestionSelf,
		PromptType:    qt,
		Extract:       ExtractByType,
		ExtractType:   qt,
	}
}

// extractAnswer post-processes the reader's reply under t's rule.
func (t QuestionTarget) extractAnswer(response string) string {
	if t.Extract == ExtractWhole {
		return strings.TrimSpace(response)
	}
	if t.Extract == ExtractBulletsWhole {
		return ExtractAnswerBullets(response, t.ExtractType)
	}
	return ExtractAnswer(response, t.ExtractType)
}

// Summary is a short description of t for a one-line diagnostic: the
// router's name, followed by each stage that does not follow the retrieval
// type.
func (t QuestionTarget) Summary() string {
	s := t.Router
	if t.PromptType != t.RetrievalType {
		s += fmt.Sprintf(" prompt=%s", t.PromptType)
	}
	if t.Extract == ExtractWhole {
		s += " extract=whole"
	} else if t.Extract == ExtractBulletsWhole {
		s += " extract=bullets"
	} else if t.ExtractType != t.PromptType {
		s += fmt.Sprintf(" extract=%s", t.ExtractType)
	}
	if t.AskerSample != (t.RetrievalType == QuestionSelf) {
		s += fmt.Sprintf(" asker_sample=%t", t.AskerSample)
	}
	return s
}

// DefaultRouter is the production router: ClassifyQuestion's regex lists,
// with every stage following the type they pick.
var DefaultRouter Router = regexRouter{name: classifierRegex, set: productionClassifier}

// regexRouter routes by one set of the classifier's regex lists.
type regexRouter struct {
	name string
	set  classifierSet
}

func (r regexRouter) Route(question string) QuestionTarget {
	t := targetForType(r.name, classifyWith(r.set, question))
	t.Classify = explainClassifyWith(r.set, question)
	return t
}

// embedRouter routes by the embedding classifier (embed_classify.go). Its
// type also sets Recall's temporal hint, on exactly when the type is
// temporal. When the model cannot be loaded it warns and routes by
// fallback, named "embed-fallback-regex", with no temporal override.
type embedRouter struct {
	fallback regexRouter
}

func (r embedRouter) Route(question string) QuestionTarget {
	qt, tr, err := routerClassifier.classify(question)
	if err != nil {
		warn.Warnf("retrieval", "embedding question router unavailable (%v); using the regex classifier", err)
		t := r.fallback.Route(question)
		t.Router = classifierEmbedFallback
		return t
	}
	t := targetForType(classifierEmbed, qt)
	t.Embed = &tr
	t.Classify = ClassifyTrace{Type: qt, PatternIndex: -1, Matched: tr.BestExemplar}
	if tr.Abstain == "" {
		t.Classify.List = classifierEmbed
	}
	t.TemporalOverride = true
	if qt == QuestionTemporal {
		t.TemporalHint = embedTemporalHint
	}
	return t
}

// promptsFromRouter takes retrieval from one router and the reader prompt
// and answer extraction from another (Experiment.KeepPrompts).
type promptsFromRouter struct {
	retrieval, prompts Router
}

func (r promptsFromRouter) Route(question string) QuestionTarget {
	t := r.retrieval.Route(question)
	p := r.prompts.Route(question)
	t.PromptType = p.PromptType
	t.Extract = p.Extract
	t.ExtractType = p.ExtractType
	return t
}

// extractModeRouter applies Experiment.Extract to another router's
// targets: "off" extracts nothing for any question, "full-default"
// returns the whole reply unless the prompt type is preference, temporal
// or aggregative, and "bullets" keeps a bullet-list answer whole where the
// by-type rule applies.
type extractModeRouter struct {
	inner Router
	mode  string
}

func (r extractModeRouter) Route(question string) QuestionTarget {
	t := r.inner.Route(question)
	switch {
	case r.mode == ExtractOff,
		r.mode == ExtractFullDefault && t.PromptType != QuestionPreference && t.PromptType != QuestionTemporal && t.PromptType != QuestionAggregative:
		t.Extract = ExtractWhole
	case r.mode == ExtractListBullets && t.Extract == ExtractByType:
		t.Extract = ExtractBulletsWhole
	}
	return t
}

// recentWorkRouter marks another router's targets with RecentWork
// (Experiment.RecencyDetect).
type recentWorkRouter struct {
	inner Router
}

func (r recentWorkRouter) Route(question string) QuestionTarget {
	t := r.inner.Route(question)
	t.RecentWork = DetectRecentWork(question)
	return t
}

// router returns the Router the experiment selects. A nil or zero
// Experiment is DefaultRouter. Classifier "embed" is the embedding router
// (falling back to the RegexSet lists); otherwise RegexSet picks the regex
// lists. KeepPrompts then takes the prompt and extraction from
// DefaultRouter, and Extract changes the extraction rule.
func (e *Experiment) router() Router {
	if e == nil {
		return DefaultRouter
	}
	base := regexRouter{name: classifierRegex, set: e.classifier()}
	if e.RegexSet == db.RegexSetReduced {
		base.name = classifierRegex + "-" + db.RegexSetReduced
	}
	var r Router = base
	if e.embedRouter() {
		r = embedRouter{fallback: base}
	}
	if e.KeepPrompts {
		r = promptsFromRouter{retrieval: r, prompts: DefaultRouter}
	}
	if e.Extract == ExtractOff || e.Extract == ExtractFullDefault || e.Extract == ExtractListBullets {
		r = extractModeRouter{inner: r, mode: e.Extract}
	}
	if e.RecencyDetect {
		r = recentWorkRouter{inner: r}
	}
	if rp := e.recencyPrior(); rp != nil {
		r = recencyPriorRouter{inner: r, prior: rp}
	}
	if e.ForceType != "" {
		r = forcedRouter{inner: r, qt: e.ForceType, promptOnly: e.ForcePromptOnly}
	}
	return r
}

// forcedRouter is Experiment.ForceType: the inner router decides, then the
// forced type replaces its decision for every stage, or, under promptOnly,
// for the reader prompt and the answer extraction only.
type forcedRouter struct {
	inner      Router
	qt         QuestionType
	promptOnly bool
}

func (r forcedRouter) Route(question string) QuestionTarget {
	t := r.inner.Route(question)
	if r.promptOnly {
		t.Router += "+forced-prompt"
		t.PromptType, t.ExtractType = r.qt, r.qt
		return t
	}
	f := targetForType(t.Router+"+forced", r.qt)
	f.Classify, f.Embed = t.Classify, t.Embed
	return f
}

// recallForTarget returns the db.RecallExperiment for e and a question
// routed to t and asked at now: e's recall fields, plus t's temporal-hint
// override, no user boost when e.UserBoostTypes leaves t's retrieval type
// out, and the recency lift when e's Recency is "lift" for t. nil when
// nothing differs from production.
func (e *Experiment) recallForTarget(t QuestionTarget, now time.Time) *db.RecallExperiment {
	rx := e.recall()
	if e.recencyFor(t) == RecencyLift && e.RecencyHalfLife > 0 {
		if rx == nil {
			rx = &db.RecallExperiment{}
		}
		rx.RecencyHalfLife, rx.RecencyNow = e.RecencyHalfLife, now
	}
	if rp := e.recencyPrior(); rp != nil {
		if w := rp.weightFor(t); w > 0 {
			if rx == nil {
				rx = &db.RecallExperiment{}
			}
			rx.RecencyHalfLife, rx.RecencyNow, rx.RecencyWeight = rp.HalfLife, now, w
		}
	}
	if !e.userBoostFor(t.RetrievalType) {
		if rx == nil {
			rx = &db.RecallExperiment{}
		}
		rx.NoUserBoost = true
	}
	if !t.TemporalOverride {
		return rx
	}
	if rx == nil {
		rx = &db.RecallExperiment{}
	}
	rx.TemporalOverride = true
	rx.TemporalHint = t.TemporalHint
	return rx
}

// userBoostFor reports whether a question of retrieval type qt keeps the
// keyword index's user boost under e.UserBoostTypes (always, when nil).
func (e *Experiment) userBoostFor(qt QuestionType) bool {
	return e == nil || e.UserBoostTypes == nil || slices.Contains(e.UserBoostTypes, qt)
}

// ParseQuestionTypes reads a comma-separated list of question type names
// ("self,preference"), as an experiment setting gives them. Every name must
// be a QuestionType; spaces around a name are ignored. An empty string is
// an error, since an empty list would mean "no type".
func ParseQuestionTypes(s string) ([]QuestionType, error) {
	var out []QuestionType
	for _, f := range strings.Split(s, ",") {
		qt := QuestionType(strings.TrimSpace(f))
		if !slices.Contains(embedRouterTypes, qt) {
			return nil, fmt.Errorf("unknown question type %q (want one of %v)", f, embedRouterTypes)
		}
		if !slices.Contains(out, qt) {
			out = append(out, qt)
		}
	}
	return out, nil
}
