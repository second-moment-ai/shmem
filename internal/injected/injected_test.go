package injected

import "testing"

func TestClassify(t *testing.T) {
	cases := []struct {
		name    string
		content string
		want    Kind
	}{
		{"plain prompt", "ship it", Human},
		{"empty", "", Human},
		{"tag mid-sentence", "why does <agent-message> leak into source=user?", Human},
		{"longer tag name", "<agent-messages>list</agent-messages>", Human},

		{"agent message with attrs", `<agent-message from="worker-1">Done: tests pass.</agent-message>`, Agent},
		{"agent message bare", "<agent-message>Done</agent-message>", Agent},
		{"cross-session with attrs", "<cross-session-message from=\"local_1\" from-name=\"fork\">\nLanded.</cross-session-message>", Agent},
		{"session preamble", "Another Claude session sent a message:\n<agent-message from=\"x\">\n[Subagent hand-back] text", Agent},
		{"hand-back", "[Subagent hand-back] The text below is the final report.", Agent},
		{"leading whitespace", "\n  <agent-message from=\"x\">hi</agent-message>", Agent},

		{"task notification", "<task-notification>\n<task-id>1</task-id></task-notification>", Harness},
		{"task notification attrs", `<task-notification id="1">done</task-notification>`, Harness},
		{"side sessions", "<side-sessions-event>finished</side-sessions-event>", Harness},
		{"ci monitor", `<ci-monitor-event pr="12">green</ci-monitor-event>`, Harness},
		{"scheduled task", `<scheduled-task name="daily">run the report</scheduled-task>`, Harness},
		{"idle notice", "[Cross-session idle notice] \"btw: are you done?\"", Harness},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := Classify(c.content); got != c.want {
				t.Errorf("Classify(%q) = %v, want %v", c.content, got, c.want)
			}
		})
	}
}
