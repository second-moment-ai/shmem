package sync

import "testing"

func TestPeople_SurviveSaveAndLoad(t *testing.T) {
	dir := t.TempDir()
	st, err := LoadState(dir, "https://example.com/mcp")
	if err != nil {
		t.Fatal(err)
	}
	st.People = map[string]string{"nina@app.example": "Nina Park"}
	if err := st.Save(); err != nil {
		t.Fatal(err)
	}
	again, err := LoadState(dir, "https://example.com/mcp")
	if err != nil {
		t.Fatal(err)
	}
	if again.People["nina@app.example"] != "Nina Park" {
		t.Errorf("reloaded people = %v", again.People)
	}
}
