package otlp

import (
	"os"
	"strings"
	"testing"
)

// The fixtures are real payloads captured off the wire from agentgateway
// v1.5.0 exporting access logs over OTLP/HTTP, so these tests pin the
// decoder against bytes the gateway actually produces rather than bytes we
// think it produces.

func decodeFixture(t *testing.T, name string) []Record {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	recs, err := Decode(b)
	if err != nil {
		t.Fatalf("decode %s: %v", name, err)
	}
	return recs
}

func TestDecodeLLMAccessLog(t *testing.T) {
	recs := decodeFixture(t, "llm_accesslog.bin")
	if len(recs) != 1 {
		t.Fatalf("want 1 record, got %d", len(recs))
	}
	r := recs[0]
	for k, want := range map[string]string{
		"gen_ai.provider.name":  "ollama",
		"gen_ai.request.model":  "qwen2.5:1.5b",
		"gen_ai.operation.name": "chat",
		"service.name":          "agentgateway",
		"protocol":              "llm",
		"shmem_btype":           "ai",
	} {
		if got := r.Attrs[k]; got != want {
			t.Errorf("attr %s = %q, want %q", k, got, want)
		}
	}
	if r.Time.IsZero() {
		t.Error("record has no timestamp")
	}
}

func TestDecodeMCPAccessLog(t *testing.T) {
	recs := decodeFixture(t, "mcp_accesslog.bin")
	if len(recs) < 4 {
		t.Fatalf("want >=4 records, got %d", len(recs))
	}

	// Identity set by the gateway's apiKey policy must survive decoding —
	// this is the whole basis of gateway-sourced attribution.
	var sawIdentity, sawToolCall bool
	for _, r := range recs {
		if r.Attrs["shmem_identity"] == "alice@acme.test" &&
			r.Attrs["shmem_team"] == "platform" &&
			r.Attrs["shmem_project"] == "acme-api" {
			sawIdentity = true
		}
		if r.Attrs["mcp.method.name"] == "tools/call" {
			sawToolCall = true
			if got := r.Attrs["gen_ai.tool.name"]; got == "" {
				t.Error("tools/call record has no gen_ai.tool.name")
			}
			if got := r.Attrs["mcp.target"]; got != "shmem" {
				t.Errorf("mcp.target = %q, want shmem", got)
			}
		}
	}
	if !sawIdentity {
		t.Error("no record carried the gateway-authenticated identity")
	}
	if !sawToolCall {
		t.Error("no tools/call record decoded")
	}
}

func TestDecodeRejectsGarbage(t *testing.T) {
	// A truncated message must error rather than silently yielding records.
	b, err := os.ReadFile("testdata/llm_accesslog.bin")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Decode(b[:len(b)/2]); err == nil {
		t.Error("truncated payload decoded without error")
	}
}

func TestDecodeEmpty(t *testing.T) {
	recs, err := Decode(nil)
	if err != nil {
		t.Fatalf("empty payload: %v", err)
	}
	if len(recs) != 0 {
		t.Errorf("want 0 records, got %d", len(recs))
	}
}

func TestAttrFallback(t *testing.T) {
	r := Record{Attrs: map[string]string{"b": "second"}}
	if got := r.Attr("a", "b"); got != "second" {
		t.Errorf("Attr fallback = %q, want second", got)
	}
	if got := r.Attr("missing"); got != "" {
		t.Errorf("Attr missing = %q, want empty", got)
	}
}

// --- recursion bounding ---

// nestKVList wraps an AnyValue in `levels` KeyValueList layers, the shape a
// hostile payload uses to drive the decoder arbitrarily deep. Each layer is
// AnyValue{kvlist_value: KeyValueList{values: [KeyValue{key:"", value: …}]}}
// and costs about eight bytes, so a 32MiB body can nest millions deep.
func nestKVList(levels int) []byte {
	// Innermost: AnyValue{string_value: "leaf"}
	inner := append([]byte{0x0A, byte(len("leaf"))}, []byte("leaf")...)
	for i := 0; i < levels; i++ {
		kv := append([]byte{0x0A, 0x00}, // KeyValue.key = ""
			append([]byte{0x12, byte(0)}, inner...)...) // KeyValue.value
		if len(inner) > 127 {
			// Keep the fixture small enough that single-byte lengths hold;
			// depth, not size, is what this exercises.
			break
		}
		kv[3] = byte(len(inner))
		list := append([]byte{0x0A, byte(len(kv))}, kv...) // KeyValueList.values
		inner = append([]byte{0x32, byte(len(list))}, list...)
		if len(inner) > 120 {
			break
		}
	}
	return inner
}

func TestAnyValueDepthIsBounded(t *testing.T) {
	// Direct: past the limit the decoder returns a marker instead of
	// recursing further.
	deep := nestKVList(64)
	got := anyValueString(deep, maxValueDepth)
	if got != "[truncated: value nested too deeply]" {
		t.Errorf("at the depth limit got %q, want the truncation marker", got)
	}
	// Below the limit it still decodes normally.
	if shallow := anyValueString(nestKVList(2), 0); shallow == "" {
		t.Error("shallow nesting should still decode")
	}
}

// A hostile payload must not take the process down. A Go stack overflow is
// fatal and uncatchable, so this test crashes the run rather than failing it
// if the depth guard regresses — which is the point.
func TestDecodeSurvivesHostileNesting(t *testing.T) {
	// Build one KeyValue whose value nests far past the limit, then wrap it
	// in the LogsData envelope so the real Decode path walks it.
	var value []byte
	value = append([]byte{0x0A, 0x04}, []byte("leaf")...)
	for i := 0; i < 5000; i++ {
		kv := []byte{0x0A, 0x01, 'n', 0x12}
		kv = append(kv, encodeLen(len(value))...)
		kv = append(kv, value...)
		list := append([]byte{0x0A}, append(encodeLen(len(kv)), kv...)...)
		value = append([]byte{0x32}, append(encodeLen(len(list)), list...)...)
	}
	attr := append([]byte{0x0A, 0x01, 'k', 0x12}, append(encodeLen(len(value)), value...)...)
	rec := append([]byte{0x32}, append(encodeLen(len(attr)), attr...)...)  // LogRecord.attributes = 6
	scope := append([]byte{0x12}, append(encodeLen(len(rec)), rec...)...)  // ScopeLogs.log_records = 2
	rl := append([]byte{0x12}, append(encodeLen(len(scope)), scope...)...) // ResourceLogs.scope_logs = 2
	body := append([]byte{0x0A}, append(encodeLen(len(rl)), rl...)...)     // LogsData.resource_logs = 1

	recs, err := Decode(body)
	if err != nil {
		t.Fatalf("hostile payload should decode, not error: %v", err)
	}
	if len(recs) != 1 {
		t.Fatalf("want 1 record, got %d", len(recs))
	}
	if v := recs[0].Attrs["k"]; !strings.Contains(v, "truncated") {
		t.Errorf("deep value should be truncated, got %.60q", v)
	}
}

func encodeLen(n int) []byte {
	var out []byte
	for n >= 0x80 {
		out = append(out, byte(n)|0x80)
		n >>= 7
	}
	return append(out, byte(n))
}

// A depth limit alone leaves a second denial of service: each nesting level
// quote-escapes the one below it, roughly doubling the text, so permitting N
// levels costs 2^N characters. This pins the output cap that makes rendering
// linear instead.
func TestRenderedOutputIsBounded(t *testing.T) {
	var value []byte
	value = append([]byte{0x0A, 0x04}, []byte("leaf")...)
	for i := 0; i < 200; i++ {
		kv := []byte{0x0A, 0x01, 'n', 0x12}
		kv = append(kv, encodeLen(len(value))...)
		kv = append(kv, value...)
		list := append([]byte{0x0A}, append(encodeLen(len(kv)), kv...)...)
		value = append([]byte{0x32}, append(encodeLen(len(list)), list...)...)
	}
	got := anyValueString(value, 0)
	if len(got) > maxRenderedLen*2 {
		t.Errorf("rendered %d chars from a %d-byte input; output is not bounded", len(got), len(value))
	}
}
