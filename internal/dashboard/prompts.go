package dashboard

import "fmt"

func accomplishmentsPrompt(context, today string, days int) string {
	return fmt.Sprintf(`Today's date is %s.

Below are conversations from the last %d days.

%s

Summarize the key accomplishments and progress made during this period.
Focus on concrete outcomes: features shipped, bugs fixed, decisions finalized, problems solved.
Use bullet points. Be specific — reference actual work, not generic descriptions.
If there's not enough context, say so briefly.`, today, days, context)
}

func openThreadsPrompt(context, today string, days int) string {
	return fmt.Sprintf(`Today's date is %s.

Below are user messages from the last %d days.

%s

Identify questions, tasks, or issues that appear to be unresolved or still open.
Look for: questions asked without clear answers, tasks mentioned but not completed,
errors or bugs discussed without resolution, work-in-progress items.
List each open thread as a bullet point with brief context.
If everything appears resolved, say so.`, today, days, context)
}

func decisionsPrompt(context, today string, days int) string {
	return fmt.Sprintf(`Today's date is %s.

Below are conversations from the last %d days.

%s

Extract the key architectural, design, or strategic decisions made during this period.
For each decision, note: what was decided, why (the reasoning or trade-off), and when.
Use bullet points. Focus on decisions that would be important for someone joining the project.
If no significant decisions are apparent, say so.`, today, days, context)
}
