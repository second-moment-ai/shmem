package cli

import (
	"bytes"
	"encoding/json"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/qa"
)

func TestPrintAskAnswerSources(t *testing.T) {
	now := time.Date(2026, 9, 10, 0, 0, 0, 0, time.Local)
	result := qa.Result{
		RawResponse: "Retries are capped at 3 [1], as Priya noted [2].",
		Citations: []qa.Citation{
			{N: 1, FactID: "8f2c1a3b-0000-4000-8000-000000000001", Title: "Runner-7 retry storm: capped retries at 3",
				Created: time.Date(2026, 9, 2, 14, 10, 0, 0, time.Local), Project: "billing", Repo: "github.com/acme/billing"},
			{N: 2, FactID: "77aa0000-0000-4000-8000-000000000002", Title: "Retry budget review",
				Created: time.Date(2026, 9, 3, 9, 0, 0, 0, time.Local), Project: "billing", From: "priya"},
		},
	}
	var buf bytes.Buffer
	printAskAnswer(&buf, result, now)
	want := `Retries are capped at 3 [1], as Priya noted [2].

Sources
  [1] Runner-7 retry storm: capped retries at 3
      Sep 2 14:10 · billing · github.com/acme/billing
      8f2c1a3b…
  [2] Retry budget review
      Sep 3 09:00 · billing · from priya
      77aa0000…
`
	if got := buf.String(); got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
}

func TestPrintAskAnswerNoSourcesWhenNothingCited(t *testing.T) {
	var buf bytes.Buffer
	printAskAnswer(&buf, qa.Result{RawResponse: "Paris."}, time.Now())
	if got := buf.String(); got != "Paris.\n" {
		t.Errorf("got %q, want the bare answer", got)
	}
}

func TestWriteAskJSONIncludesCitations(t *testing.T) {
	var buf bytes.Buffer
	created := time.Date(2026, 9, 2, 14, 10, 0, 0, time.UTC)
	err := writeAskJSON(&buf, askJSON{
		Answer:    "Capped at 3 [1].",
		Citations: []qa.Citation{{N: 1, FactID: "f1", Title: "retry cap", Created: created, Project: "billing"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Answer    string `json:"answer"`
		Citations []struct {
			N       int    `json:"n"`
			FactID  string `json:"fact_id"`
			Title   string `json:"title"`
			Created string `json:"created"`
			Project string `json:"project"`
		} `json:"citations"`
	}
	if err := json.Unmarshal(buf.Bytes(), &got); err != nil {
		t.Fatalf("%v\n%s", err, buf.String())
	}
	if got.Answer != "Capped at 3 [1]." || len(got.Citations) != 1 || got.Citations[0].FactID != "f1" ||
		got.Citations[0].Created != "2026-09-02T14:10:00Z" || got.Citations[0].Project != "billing" {
		t.Errorf("unexpected JSON:\n%s", buf.String())
	}

	buf.Reset()
	if err := writeAskJSON(&buf, askJSON{Answer: "remote answer"}); err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(buf.Bytes(), []byte(`"citations": []`)) {
		t.Errorf("no citations should encode as an empty list:\n%s", buf.String())
	}
}
