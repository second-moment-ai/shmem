package sync

import (
	"strings"
	"testing"
	"time"
)

func TestLostSpaces_SurviveSaveAndLoad(t *testing.T) {
	dir := t.TempDir()
	st, err := LoadState(dir, "https://example.com/mcp")
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 10, 26, 12, 0, 0, 0, time.UTC)
	st.recordLostSpace(LostSpace{Space: "alice/notes", Removed: 20000, At: at})
	if err := st.Save(); err != nil {
		t.Fatal(err)
	}

	again, err := LoadState(dir, "https://example.com/mcp")
	if err != nil {
		t.Fatal(err)
	}
	if len(again.LostSpaces) != 1 || again.LostSpaces[0].Space != "alice/notes" ||
		again.LostSpaces[0].Removed != 20000 || !again.LostSpaces[0].At.Equal(at) {
		t.Errorf("reloaded lost spaces = %+v", again.LostSpaces)
	}
}

func TestRecordLostSpace_KeepsNewest(t *testing.T) {
	var st State
	for i := 0; i < maxLostSpaces+5; i++ {
		st.recordLostSpace(LostSpace{Space: "alice/notes", Removed: i})
	}
	if len(st.LostSpaces) != maxLostSpaces {
		t.Fatalf("kept %d entries, want %d", len(st.LostSpaces), maxLostSpaces)
	}
	if got := st.LostSpaces[len(st.LostSpaces)-1].Removed; got != maxLostSpaces+4 {
		t.Errorf("newest entry Removed = %d, want %d", got, maxLostSpaces+4)
	}
}

func TestLostSpacesSince_DropsOldEntries(t *testing.T) {
	now := time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC)
	st := State{LostSpaces: []LostSpace{
		{Space: "alice/old", Removed: 3, At: now.Add(-40 * 24 * time.Hour)},
		{Space: "alice/notes", Removed: 1, At: now.Add(-2 * 24 * time.Hour)},
	}}
	got := formatLostSpaces(st.LostSpacesSince(now.Add(-lostSpaceWindow)))
	if strings.Contains(got, "alice/old") {
		t.Errorf("notice still mentions a space dropped 40 days ago:\n%s", got)
	}
	if !strings.Contains(got, "alice/notes is no longer shared with you; sync removed 1 of its fact from this store") {
		t.Errorf("notice = %q", got)
	}
}

func TestFormatLostSpaces_EmptyIsSilent(t *testing.T) {
	if got := formatLostSpaces(nil); got != "" {
		t.Errorf("formatLostSpaces(nil) = %q, want empty", got)
	}
}

func TestClearLostSpace_RemovesOnlyThatSpace(t *testing.T) {
	st := State{LostSpaces: []LostSpace{{Space: "alice/notes"}, {Space: "carol/plans"}, {Space: "alice/notes"}}}
	st.clearLostSpace("alice/notes")
	if len(st.LostSpaces) != 1 || st.LostSpaces[0].Space != "carol/plans" {
		t.Errorf("after clearing alice/notes: %+v", st.LostSpaces)
	}
}
