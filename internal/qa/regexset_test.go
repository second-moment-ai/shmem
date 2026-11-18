package qa

import (
	"testing"

	"github.com/second-moment-ai/shmem/internal/db"
)

// regexSetQuestions covers every classifier list, the removed patterns and
// the "how many days" rule.
var regexSetQuestions = []string{
	"Who am I?",
	"What do you know about me?",
	"How many books did I read?",
	"How many days ago did I move?",
	"List all the restaurants we went to.",
	"How often do I run?",
	"Can you count the trips?",
	"What are all the places I visited?",
	"What books has Caroline read?",
	"What has Melanie painted this year?",
	"Which of Caroline's friends came?",
	"When did I start the job?",
	"What did I do before the trip?",
	"What happened after I moved?",
	"What was the first time I went skiing?",
	"What is my most recent purchase?",
	"Can you recommend a restaurant?",
	"Any suggestions for dinner?",
	"What is my favorite color?",
	"What gift should I buy?",
	"Do you think I should go?",
	"What do you think of my plan?",
	"Any good recommendations?",
	"What should I cook tonight?",
	"Any tips for the interview?",
	"Where do I currently live?",
	"What is my latest project?",
	"Do I still live in Boston?",
	"What am I reading these days?",
	"What is my job right now?",
	"What is the capital of France?",
}

func TestRegexSetOffIsProduction(t *testing.T) {
	for _, exp := range []*Experiment{nil, {}, {TimeFilter: "narrow"}} {
		cs := exp.classifier()
		for _, q := range regexSetQuestions {
			if got, want := classifyWith(cs, q), ClassifyQuestion(q); got != want {
				t.Errorf("%+v %q: %q, production %q", exp, q, got, want)
			}
			if got, want := explainClassifyWith(cs, q), explainClassify(q); got != want {
				t.Errorf("%+v %q: trace %+v, production %+v", exp, q, got, want)
			}
		}
	}
	if (&Experiment{TimeFilter: "narrow"}).recall() != nil {
		t.Error("recall experiment set without a recall field")
	}
}

func TestRegexSetReduced(t *testing.T) {
	cs := (&Experiment{RegexSet: db.RegexSetReduced}).classifier()
	for _, c := range []struct {
		q          string
		prod, want QuestionType
	}{
		// Removed patterns no longer fire.
		{"Can you count the trips?", QuestionAggregative, QuestionDefault},
		{"What are all the places I visited?", QuestionAggregative, QuestionDefault},
		{"What books did I buy?", QuestionAggregative, QuestionDefault},
		{"What has Melanie painted this year?", QuestionAggregative, QuestionDefault},
		{"Which of Caroline's friends came?", QuestionAggregative, QuestionDefault},
		{"What did I do before the trip?", QuestionTemporal, QuestionDefault},
		{"Can you recommend a restaurant?", QuestionPreference, QuestionDefault},
		{"Any suggestions for dinner?", QuestionPreference, QuestionDefault},
		{"What is my favorite color?", QuestionPreference, QuestionDefault},
		{"Remind me what gift I gave Sam.", QuestionPreference, QuestionDefault},
		{"Do you think I should go?", QuestionPreference, QuestionDefault},
		{"Any good recommendations?", QuestionPreference, QuestionDefault},
		{"Where do I currently live?", QuestionKnowledgeUpdate, QuestionDefault},
		{"What is my latest project?", QuestionKnowledgeUpdate, QuestionDefault},
		{"Do I still live in Boston?", QuestionKnowledgeUpdate, QuestionDefault},
		// A removed pattern can let a later list decide.
		{"What is my favorite thing to do these days?", QuestionPreference, QuestionKnowledgeUpdate},
		// Kept patterns still fire.
		{"Who am I?", QuestionSelf, QuestionSelf},
		{"How many books did I read?", QuestionAggregative, QuestionAggregative},
		{"How many days ago did I move?", QuestionTemporal, QuestionTemporal},
		{"List all the restaurants we went to.", QuestionAggregative, QuestionAggregative},
		{"How often do I run?", QuestionAggregative, QuestionAggregative},
		{"When did I start the job?", QuestionTemporal, QuestionTemporal},
		{"What was the first time I went skiing?", QuestionTemporal, QuestionTemporal},
		{"What should I cook tonight?", QuestionPreference, QuestionPreference},
		{"Any tips for the interview?", QuestionPreference, QuestionPreference},
		{"What am I reading these days?", QuestionKnowledgeUpdate, QuestionKnowledgeUpdate},
		{"What is my job right now?", QuestionKnowledgeUpdate, QuestionKnowledgeUpdate},
	} {
		if got := ClassifyQuestion(c.q); got != c.prod {
			t.Errorf("production %q = %q, want %q", c.q, got, c.prod)
		}
		if got := classifyWith(cs, c.q); got != c.want {
			t.Errorf("reduced %q = %q, want %q", c.q, got, c.want)
		}
		if got := explainClassifyWith(cs, c.q).Type; got != c.want {
			t.Errorf("reduced trace %q = %q, want %q", c.q, got, c.want)
		}
	}
	// Exactly the listed patterns are gone.
	for _, l := range []struct {
		name          string
		prod, reduced int
		removed       []string
	}{
		{"aggregative", len(aggregativePatterns), len(cs.aggregative), classifierRemoved.aggregative},
		{"temporal", len(temporalPatterns), len(cs.temporal), classifierRemoved.temporal},
		{"preference", len(preferencePatterns), len(cs.preference), classifierRemoved.preference},
		{"knowledge-update", len(knowledgeUpdatePatterns), len(cs.knowledgeUpdate), classifierRemoved.knowledgeUpdate},
		{"self", len(selfPatterns), len(cs.self), nil},
	} {
		if l.prod-l.reduced != len(l.removed) {
			t.Errorf("%s: %d -> %d patterns, want %d removed", l.name, l.prod, l.reduced, len(l.removed))
		}
	}
	rx := (&Experiment{RegexSet: db.RegexSetReduced}).recall()
	if rx == nil || rx.RegexSet != db.RegexSetReduced {
		t.Errorf("recall experiment = %+v, want RegexSet reduced", rx)
	}
}
