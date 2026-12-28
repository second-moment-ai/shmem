package agentnote

import "testing"

func TestStripRemovesTrailingNotes(t *testing.T) {
	answer := "[single-session, 3 facts]\n\nThe limiter reset on deploy.\n\nIt was fixed in v2."
	local := Local("answers come from a local model", "Add an API key for better ones.")
	for name, in := range map[string]string{
		"none":      answer,
		"telemetry": Append(answer, TelemetryOffer),
		"local":     Append(answer, local),
		"both":      Append(Append(answer, local), TelemetryOffer),
		"trim":      Append(answer, TrimPrefix+"3 of 9 retrieved facts were left out to fit the context budget.]"),
		"trim+tele": Append(Append(answer, TrimPrefix+"1 long fact was cut to an excerpt.]"), TelemetryOffer),
		"trailing":  Append(answer, TelemetryOffer) + "\n",
		"digest":    Append(answer, DigestReminder),
		"tele+dig":  Append(Append(answer, TelemetryOffer), DigestReminder),
	} {
		if got := Strip(in); got != answer {
			t.Errorf("%s: Strip = %q, want %q", name, got, answer)
		}
	}
}

// Text that only mentions a note, or a parenthesized last paragraph of
// the answer itself, stays.
func TestStripKeepsTheAnswer(t *testing.T) {
	for _, in := range []string{
		"The note said " + TelemetryOffer + " at the end.",
		"Answer.\n\n(see the deploy log)",
	} {
		if got := Strip(in); got != in {
			t.Errorf("Strip(%q) = %q", in, got)
		}
	}
}
