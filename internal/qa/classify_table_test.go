package qa

import "testing"

// TestClassifyQuestionTable pins the routing of benchmark-style phrasing.
// The questions are invented; they echo the shapes the classifier was tuned
// on without copying any dataset question.
func TestClassifyQuestionTable(t *testing.T) {
	cases := []struct {
		q    string
		want QuestionType
	}{
		// self wins over everything, and only for questions about the asker.
		{"How much do you know about me?", QuestionSelf},
		{"What do I usually eat for breakfast?", QuestionDefault},

		// recall of one earlier exchange stays a single lookup.
		{"Can you remind me how many chapters were in the novel you recommended?", QuestionDefault},
		{"In our previous chat, how many stops did the itinerary have?", QuestionDefault},

		// temporal: relative dates, which-came-first, ordering.
		{"I mentioned a concert three weeks ago. Who played?", QuestionTemporal},
		{"Who did I have dinner with last Friday?", QuestionTemporal},
		{"Which did I buy first, the kayak or the paddleboard?", QuestionTemporal},
		{"Which happened first, the move or the new job?", QuestionTemporal},
		{"What is the order of the museums I visited, starting from the earliest?", QuestionTemporal},
		{"How many days passed between the interview and the offer?", QuestionTemporal},
		{"Which bike did I ride most recently, the road bike or the hybrid?", QuestionTemporal},
		{"How long had I been running before I joined the club?", QuestionTemporal},
		{"What time do I leave the office?", QuestionTemporal},

		// aggregative: sums, averages, differences, counts.
		{"What is the total cost of the tent and the sleeping bag?", QuestionAggregative},
		{"How many hours did I spend hiking in total?", QuestionAggregative},
		{"What is the average price of the three lamps I looked at?", QuestionAggregative},
		{"How much more did the blue sofa cost compared to the grey one?", QuestionAggregative},
		{"How much did I spend on train tickets?", QuestionAggregative},
		{"How many concerts have I been to in the past month?", QuestionAggregative},
		{"What percentage of my savings went to the trip?", QuestionAggregative},

		// knowledge-update: present value of something that changed.
		{"How many guitars do I currently own?", QuestionKnowledgeUpdate},
		{"How many stamps have I added to my album so far?", QuestionKnowledgeUpdate},
		{"How many miles have I logged since I started training?", QuestionKnowledgeUpdate},
		{"Where do I keep my spare keys now?", QuestionKnowledgeUpdate},
		{"What was my previous job title?", QuestionKnowledgeUpdate},
		{"Did I switch to a different running shoe brand?", QuestionKnowledgeUpdate},

		// preference beats the update cue in "current setup".
		{"Any tips for accessories that would complement my current setup?", QuestionPreference},
		{"Can you suggest a podcast for my commute?", QuestionPreference},

		// default: a single remembered fact.
		{"Where did I buy my winter coat?", QuestionDefault},
		{"What is the name of my neighbour's dog?", QuestionDefault},
	}
	for _, c := range cases {
		if got := ClassifyQuestion(c.q); got != c.want {
			t.Errorf("ClassifyQuestion(%q) = %q, want %q", c.q, got, c.want)
		}
	}
}
