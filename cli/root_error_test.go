package cli

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestErrorTextExplainsSandboxBlockedTLS(t *testing.T) {
	blocked := fmt.Errorf("ask: %w", errors.New(`Post "https://example.com/mcp": tls: failed to verify certificate: x509: OSStatus -26276`))
	got := errorText(blocked)
	if !strings.HasPrefix(got, "Error: ask: ") || !strings.Contains(got, "sandbox is blocking the certificate check") {
		t.Fatalf("errorText = %q, want the error followed by the sandbox hint", got)
	}

	other := errors.New("tls: failed to verify certificate: x509: certificate signed by unknown authority")
	if got := errorText(other); strings.Contains(got, "sandbox") {
		t.Fatalf("errorText = %q, want no sandbox hint for an ordinary certificate error", got)
	}
}
