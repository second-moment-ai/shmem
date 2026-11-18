package qa

import (
	"testing"
	"time"
)

func TestExtractTimeFilter(t *testing.T) {
	now := time.Date(2026, 5, 27, 10, 0, 0, 0, time.UTC)
	day := 24 * time.Hour
	tests := []struct {
		question      string
		since, before time.Duration // 0 means unset
	}{
		// No window: these phrases usually mean far more than an hour or a day.
		{"What did Alice recently buy?", 0, 0},
		{"What did I just now decide?", 0, 0},
		{"What did Bob just finish?", 0, 0},
		{"Just tell me where the config lives.", 0, 0},
		{"What did we ship today?", 0, 0},

		// "in the last/past week" is the last seven days.
		{"What changed in the last week?", 7 * day, 0},
		{"What changed in the past week?", 7 * day, 0},

		// Unchanged.
		{"What happened last week?", 14 * day, 7 * day},
		{"What happened this week?", 7 * day, 0},
		{"What happened the past week?", 7 * day, 0},
		{"What happened yesterday?", 2 * day, day},
		{"What happened in the last hour?", time.Hour, 0},
		{"What happened in the last 3 days?", 3 * day, 0},
		{"What happened in the last 2 weeks?", 14 * day, 0},
		{"What happened this month?", 30 * day, 0},
		{"What happened 10 minutes ago?", 15 * time.Minute, 5 * time.Minute},
		{"Where does Alice live?", 0, 0},
	}
	for _, tt := range tests {
		t.Run(tt.question, func(t *testing.T) {
			got := extractTimeFilter(tt.question, now)
			var wantSince, wantBefore time.Time
			if tt.since > 0 {
				wantSince = now.Add(-tt.since)
			}
			if tt.before > 0 {
				wantBefore = now.Add(-tt.before)
			}
			if !got.Since.Equal(wantSince) || !got.Before.Equal(wantBefore) {
				t.Errorf("Since=%v Before=%v, want Since=%v Before=%v",
					got.Since, got.Before, wantSince, wantBefore)
			}
		})
	}
}
