package cli

import (
	"bytes"
	"encoding/json"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/qa"
	"github.com/second-moment-ai/shmem/internal/remotedb"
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

// A remote answer with the structured result prints like a local one; an
// older server's text prints as it came.
func TestPrintRemoteAnswer(t *testing.T) {
	now := time.Date(2026, 9, 10, 0, 0, 0, 0, time.Local)
	five := 5
	structured := remotedb.AskResult{
		FactsConsulted: &five,
		Text:           "[default, 1 facts]\n\nCapped at 3 [1].\n\nSources\n  [1] retry cap\n      f1-full-id",
		Structured:     true,
		Answer:         "Capped at 3 [1].",
		Citations:      []qa.Citation{{N: 1, FactID: "8f2c1a3b-0000-4000-8000-000000000001", Title: "retry cap", From: "priya"}},
	}
	var buf bytes.Buffer
	if err := printRemoteAnswer(&buf, structured, false, now); err != nil {
		t.Fatal(err)
	}
	want := "Capped at 3 [1].\n\nSources\n  [1] retry cap\n      from priya\n      8f2c1a3b…\n"
	if buf.String() != want {
		t.Errorf("got\n%s\nwant\n%s", buf.String(), want)
	}

	buf.Reset()
	if err := printRemoteAnswer(&buf, structured, true, now); err != nil {
		t.Fatal(err)
	}
	var got askJSON
	if err := json.Unmarshal(buf.Bytes(), &got); err != nil || got.Answer != "Capped at 3 [1]." || len(got.Citations) != 1 || got.Citations[0].From != "priya" ||
		got.FactsConsulted == nil || *got.FactsConsulted != 5 {
		t.Errorf("json = %s (%v)", buf.String(), err)
	}

	buf.Reset()
	old := remotedb.AskResult{Text: "plain answer from an older server"}
	if err := printRemoteAnswer(&buf, old, false, now); err != nil || buf.String() != old.Text+"\n" {
		t.Errorf("text fallback = %q (%v)", buf.String(), err)
	}
	// An older server reports no count: --json leaves it out rather
	// than claiming zero facts.
	buf.Reset()
	if err := printRemoteAnswer(&buf, old, true, now); err != nil || bytes.Contains(buf.Bytes(), []byte("facts_consulted")) {
		t.Errorf("text fallback json = %s (%v)", buf.String(), err)
	}
}

// With a dashboard running for the store, each source links to the fact's
// permalink in place of its id prefix, and --json carries the url.
func TestAskSourcesLinkToDashboard(t *testing.T) {
	cites := []qa.Citation{{N: 1, FactID: "8f2c1a3b-0000-4000-8000-000000000001", Title: "retry cap"}}
	linkCitations(cites, "")
	if cites[0].URL != "" {
		t.Fatalf("no dashboard: url = %q", cites[0].URL)
	}
	linkCitations(cites, "http://127.0.0.1:8706")
	var buf bytes.Buffer
	printAskAnswer(&buf, qa.Result{RawResponse: "Capped at 3 [1].", Citations: cites}, time.Now())
	want := "Capped at 3 [1].\n\nSources\n  [1] retry cap\n      http://127.0.0.1:8706/#/fact/8f2c1a3b-0000-4000-8000-000000000001\n"
	if buf.String() != want {
		t.Errorf("got\n%s\nwant\n%s", buf.String(), want)
	}
	buf.Reset()
	if err := writeAskJSON(&buf, askJSON{Answer: "x", Citations: cites}); err != nil || !bytes.Contains(buf.Bytes(), []byte(`"url": "http://127.0.0.1:8706/#/fact/8f2c1a3b-0000-4000-8000-000000000001"`)) {
		t.Errorf("json lacks the url:\n%s", buf.String())
	}
}
