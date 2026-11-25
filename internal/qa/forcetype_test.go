package qa

import "testing"

func TestForceTypeReplacesEveryStage(t *testing.T) {
	q := "What did I eat for lunch?" // the regex classifier says default
	if got := ClassifyQuestion(q); got != QuestionDefault {
		t.Fatalf("precondition: classifier says %s, want default", got)
	}
	tg := (&Experiment{ForceType: QuestionAggregative}).router().Route(q)
	if tg.RetrievalType != QuestionAggregative || tg.PromptType != QuestionAggregative || tg.ExtractType != QuestionAggregative {
		t.Fatalf("forced target = %+v, want aggregative for every stage", tg)
	}
}

func TestForcePromptOnlyKeepsRetrievalType(t *testing.T) {
	q := "What did I eat for lunch?"
	tg := (&Experiment{ForceType: QuestionTemporal, ForcePromptOnly: true}).router().Route(q)
	if tg.RetrievalType != QuestionDefault {
		t.Fatalf("retrieval type = %s, want the classifier's default", tg.RetrievalType)
	}
	if tg.PromptType != QuestionTemporal || tg.ExtractType != QuestionTemporal {
		t.Fatalf("prompt/extract = %s/%s, want temporal", tg.PromptType, tg.ExtractType)
	}
}
