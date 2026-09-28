package llm

import (
	"net/http"
	"testing"
	"time"
)

// The three HTTP providers deliberately back off differently, and nothing
// covered that until now. These are characterization tests: they assert the
// policies as they actually behave, so a later attempt to unify the retry
// loops has something to prove equivalence against. Both functions are pure
// given a response, so none of this sleeps.

func respWith(status int, retryAfter string) *http.Response {
	r := &http.Response{StatusCode: status, Header: http.Header{}}
	if retryAfter != "" {
		r.Header.Set("Retry-After", retryAfter)
	}
	return r
}

func TestOpenAIRetryWait(t *testing.T) {
	cases := []struct {
		name    string
		attempt int
		status  int
		after   string
		want    time.Duration
	}{
		{"non-429 is plain exponential", 0, 500, "", 1 * time.Second},
		{"non-429 grows with attempt", 3, 500, "", 8 * time.Second},
		{"non-429 ignores Retry-After", 0, 503, "30", 1 * time.Second},
		{"429 floors at 5s", 0, 429, "", 5 * time.Second},
		{"429 above the floor is exponential", 3, 429, "", 8 * time.Second},
		{"429 honours a larger Retry-After", 0, 429, "30", 30 * time.Second},
		{"429 ignores a smaller Retry-After", 4, 429, "2", 16 * time.Second},
		{"429 caps at 60s", 10, 429, "", 60 * time.Second},
		{"429 caps an oversized Retry-After", 0, 429, "600", 60 * time.Second},
		{"429 survives an unparseable Retry-After", 0, 429, "Wed, 21 Oct 2026 07:28:00 GMT", 5 * time.Second},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := openAIRetryWait(c.attempt, respWith(c.status, c.after)); got != c.want {
				t.Errorf("openAIRetryWait(%d, %d) = %v, want %v", c.attempt, c.status, got, c.want)
			}
		})
	}
}

func TestGeminiRetryWait(t *testing.T) {
	cases := []struct {
		name    string
		attempt int
		status  int
		after   string
		want    time.Duration
	}{
		{"non-429 is plain exponential", 0, 500, "", 1 * time.Second},
		{"non-429 grows with attempt", 3, 500, "", 8 * time.Second},
		{"429 floors at 10s, not OpenAI's 5s", 0, 429, "", 10 * time.Second},
		{"429 above the floor is exponential", 4, 429, "", 16 * time.Second},
		{"429 caps at 60s", 10, 429, "", 60 * time.Second},
		{"429 ignores Retry-After by design", 0, 429, "30", 10 * time.Second},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := geminiRetryWait(c.attempt, respWith(c.status, c.after)); got != c.want {
				t.Errorf("geminiRetryWait(%d, %d) = %v, want %v", c.attempt, c.status, got, c.want)
			}
		})
	}
}

// The two policies differ on purpose. If a refactor ever collapses them into
// one, this is the test that should fail and force the question.
func TestRetryPoliciesDifferOnPurpose(t *testing.T) {
	r := respWith(429, "")
	oa, gm := openAIRetryWait(0, r), geminiRetryWait(0, r)
	if oa == gm {
		t.Errorf("the 429 floors are meant to differ (OpenAI 5s, Gemini 10s); both returned %v — "+
			"if that is now intentional, update this test and say why", oa)
	}

	withHeader := respWith(429, "30")
	if openAIRetryWait(0, withHeader) == geminiRetryWait(0, withHeader) {
		t.Error("OpenAI honours Retry-After and Gemini ignores it; they should not agree here")
	}
}
