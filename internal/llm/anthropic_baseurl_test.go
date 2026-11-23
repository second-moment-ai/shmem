package llm

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	anthropic "github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
)

// recordingTransport answers every request with a canned Messages reply and
// keeps the URL it was sent to, so a test can see where a client would have
// called without touching the network.
type recordingTransport struct{ urls []string }

func (rt *recordingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	rt.urls = append(rt.urls, r.URL.String())
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body: io.NopCloser(strings.NewReader(`{"id":"msg_1","type":"message","role":"assistant","model":"m",
			"content":[{"type":"text","text":"ok"}],
			"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`)),
		Request: r,
	}, nil
}

func anthropicRequestURL(t *testing.T) string {
	t.Helper()
	rt := &recordingTransport{}
	opts := append(AnthropicClientOptions(""), option.WithHTTPClient(&http.Client{Transport: rt}))
	client := anthropic.NewClient(opts...)
	_, err := client.Messages.New(context.Background(), anthropic.MessageNewParams{
		Model:     "m",
		MaxTokens: 16,
		Messages:  []anthropic.MessageParam{anthropic.NewUserMessage(anthropic.NewTextBlock("q"))},
	})
	if err != nil {
		t.Fatalf("Messages.New: %v", err)
	}
	if len(rt.urls) != 1 {
		t.Fatalf("got %d requests, want 1: %v", len(rt.urls), rt.urls)
	}
	return rt.urls[0]
}

// A defined-but-empty ANTHROPIC_BASE_URL is what `ANTHROPIC_BASE_URL=` in an
// env file, or `${ANTHROPIC_BASE_URL:-}` in a compose file, produces. The SDK
// would take the empty string as the endpoint and fail every call with
// `unsupported protocol scheme ""`; it must mean "unset" instead. So must a
// value that is only control whitespace, which the SDK cannot even parse: a
// "\r" is what a CRLF env file leaves behind.
func TestAnthropicClientOptions_EmptyBaseURLMeansDefault(t *testing.T) {
	for name, value := range map[string]string{"empty": "", "blank": "  ", "cr": "\r", "tab": "\t"} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("ANTHROPIC_BASE_URL", value)
			t.Setenv("SHMEM_ANTHROPIC_KEY", "sk-ant-test")

			if got, want := anthropicRequestURL(t), "https://api.anthropic.com/v1/messages"; got != want {
				t.Errorf("request went to %q, want %q", got, want)
			}
		})
	}
}

// A real ANTHROPIC_BASE_URL (a gateway or proxy) must still win.
func TestAnthropicClientOptions_SetBaseURLIsKept(t *testing.T) {
	t.Setenv("ANTHROPIC_BASE_URL", "https://llm-gateway.example.com")
	t.Setenv("SHMEM_ANTHROPIC_KEY", "sk-ant-test")

	if got, want := anthropicRequestURL(t), "https://llm-gateway.example.com/v1/messages"; got != want {
		t.Errorf("request went to %q, want %q", got, want)
	}
}
