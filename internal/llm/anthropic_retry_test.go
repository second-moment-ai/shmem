package llm

import (
	"errors"
	"fmt"
	"net"
	"testing"

	anthropic "github.com/anthropics/anthropic-sdk-go"
)

func TestAnthropicRetryable(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"400 prompt too long", &anthropic.Error{StatusCode: 400}, false},
		{"401 bad key", &anthropic.Error{StatusCode: 401}, false},
		{"404", &anthropic.Error{StatusCode: 404}, false},
		{"422", &anthropic.Error{StatusCode: 422}, false},
		{"429 rate limit", &anthropic.Error{StatusCode: 429}, true},
		{"500 server", &anthropic.Error{StatusCode: 500}, true},
		{"503 overloaded", &anthropic.Error{StatusCode: 503}, true},
		{"wrapped 400", fmt.Errorf("synthesis: %w", &anthropic.Error{StatusCode: 400}), false},
		{"network timeout (no status)", &net.OpError{Op: "dial"}, true},
		{"generic error", errors.New("boom"), true},
	}
	for _, c := range cases {
		if got := anthropicRetryable(c.err); got != c.want {
			t.Errorf("%s: anthropicRetryable = %v, want %v", c.name, got, c.want)
		}
	}
}
