// Package otlp decodes OTLP log payloads delivered over OTLP/HTTP.
//
// agentgateway exports access logs as OpenTelemetry LogRecords with
// Content-Type application/x-protobuf. We decode only the handful of fields
// shmem needs — resource attributes, record attributes, body and timestamps
// — with a small wire-format reader rather than depending on the generated
// OTel proto packages. Pulling the protobuf runtime and the full otlp proto
// tree into a single-binary distribution to read one message type is a poor
// trade; the LogsData schema is stable and the subset below is short.
package otlp

import (
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Record is one decoded OTel LogRecord, flattened to the shape shmem
// consumes: resource attributes and record attributes merged into a single
// string map, with record attributes winning on collision.
type Record struct {
	Time     time.Time
	Body     string
	TraceID  string
	SpanID   string
	Severity string
	Attrs    map[string]string
}

// Attr returns the first non-empty attribute among keys, or "".
func (r Record) Attr(keys ...string) string {
	for _, k := range keys {
		if v, ok := r.Attrs[k]; ok && v != "" {
			return v
		}
	}
	return ""
}

var errTruncated = errors.New("otlp: truncated protobuf message")

// maxValueDepth bounds AnyValue nesting. AnyValue is mutually recursive
// (a kvlist or array value holds more AnyValues), and the receiver decodes
// up to 32MiB of protobuf that arrives unauthenticated by default. Each
// nesting level costs about eight bytes on the wire, so an unbounded
// decoder can be driven millions of levels deep — and a Go stack overflow
// is a fatal error that recover() cannot catch, taking the whole ingest
// process down with it. Real telemetry nests two or three deep.
const maxValueDepth = 16

// maxRenderedLen bounds the text one composite AnyValue renders to.
//
// A depth limit alone is not enough. Rendering quotes each nested value, and
// escaping the quotes inside it roughly doubles its length, so N permitted
// levels cost about 2^N characters — at depth 32 that is billions, trading a
// stack overflow for memory exhaustion. Capping the rendered length keeps the
// output linear in the cap no matter how the input nests.
const maxRenderedLen = 8192

// Decode parses a serialized opentelemetry.proto.logs.v1.LogsData message
// into flat records. Unknown fields are skipped, so newer agentgateway
// versions that add fields still decode cleanly.
func Decode(buf []byte) ([]Record, error) {
	var out []Record
	// LogsData.resource_logs = 1
	err := eachField(buf, func(num, wire int, val []byte) error {
		if num != 1 || wire != 2 {
			return nil
		}
		return decodeResourceLogs(val, &out)
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func decodeResourceLogs(buf []byte, out *[]Record) error {
	resAttrs := map[string]string{}
	var scopes [][]byte
	err := eachField(buf, func(num, wire int, val []byte) error {
		if wire != 2 {
			return nil
		}
		switch num {
		case 1: // Resource resource
			return eachField(val, func(n, w int, v []byte) error {
				if n == 1 && w == 2 { // Resource.attributes
					return decodeKeyValue(v, resAttrs, 0)
				}
				return nil
			})
		case 2: // repeated ScopeLogs scope_logs
			scopes = append(scopes, val)
		}
		return nil
	})
	if err != nil {
		return err
	}
	for _, sc := range scopes {
		if err := decodeScopeLogs(sc, resAttrs, out); err != nil {
			return err
		}
	}
	return nil
}

func decodeScopeLogs(buf []byte, resAttrs map[string]string, out *[]Record) error {
	// ScopeLogs.log_records = 2
	return eachField(buf, func(num, wire int, val []byte) error {
		if num != 2 || wire != 2 {
			return nil
		}
		rec, err := decodeLogRecord(val, resAttrs)
		if err != nil {
			return err
		}
		*out = append(*out, rec)
		return nil
	})
}

func decodeLogRecord(buf []byte, resAttrs map[string]string) (Record, error) {
	rec := Record{Attrs: make(map[string]string, len(resAttrs)+16)}
	for k, v := range resAttrs {
		rec.Attrs[k] = v
	}
	var unixNano, observedNano uint64
	err := eachField(buf, func(num, wire int, val []byte) error {
		switch {
		case num == 1 && wire == 1: // time_unix_nano
			unixNano = binary.LittleEndian.Uint64(val)
		case num == 11 && wire == 1: // observed_time_unix_nano
			observedNano = binary.LittleEndian.Uint64(val)
		case num == 3 && wire == 2: // severity_text
			rec.Severity = string(val)
		case num == 5 && wire == 2: // AnyValue body
			rec.Body = anyValueString(val, 0)
		case num == 6 && wire == 2: // repeated KeyValue attributes
			return decodeKeyValue(val, rec.Attrs, 0)
		case num == 9 && wire == 2: // trace_id
			rec.TraceID = hex.EncodeToString(val)
		case num == 10 && wire == 2: // span_id
			rec.SpanID = hex.EncodeToString(val)
		}
		return nil
	})
	if err != nil {
		return rec, err
	}
	if unixNano == 0 {
		unixNano = observedNano
	}
	if unixNano != 0 {
		rec.Time = time.Unix(0, int64(unixNano)).UTC()
	}
	return rec, nil
}

// decodeKeyValue decodes one KeyValue{key=1, value=2} into dst.
func decodeKeyValue(buf []byte, dst map[string]string, depth int) error {
	var key, val string
	err := eachField(buf, func(num, wire int, v []byte) error {
		if wire != 2 {
			return nil
		}
		switch num {
		case 1:
			key = string(v)
		case 2:
			val = anyValueString(v, depth)
		}
		return nil
	})
	if err != nil {
		return err
	}
	if key != "" {
		dst[key] = val
	}
	return nil
}

// anyValueString renders an AnyValue as a string. Composite values (arrays,
// kvlists) render as JSON so structured tool arguments survive into a fact
// body instead of being dropped.
func anyValueString(buf []byte, depth int) string {
	if depth >= maxValueDepth {
		return "[truncated: value nested too deeply]"
	}
	var out string
	_ = eachField(buf, func(num, wire int, v []byte) error {
		switch {
		case num == 1 && wire == 2: // string_value
			out = string(v)
		case num == 2 && wire == 0: // bool_value
			n, _ := binary.Uvarint(v)
			out = strconv.FormatBool(n != 0)
		case num == 3 && wire == 0: // int_value
			n, _ := binary.Uvarint(v)
			out = strconv.FormatInt(int64(n), 10)
		case num == 4 && wire == 1: // double_value
			out = strconv.FormatFloat(math.Float64frombits(binary.LittleEndian.Uint64(v)), 'g', -1, 64)
		case num == 5 && wire == 2: // ArrayValue
			out = renderArray(v, depth+1)
		case num == 6 && wire == 2: // KeyValueList
			out = renderKVList(v, depth+1)
		case num == 7 && wire == 2: // bytes_value
			out = string(v)
		}
		return nil
	})
	return out
}

func renderArray(buf []byte, depth int) string {
	var parts []string
	total := 0
	truncated := false
	_ = eachField(buf, func(num, wire int, v []byte) error {
		if num != 1 || wire != 2 || truncated {
			return nil
		}
		p := strconv.Quote(anyValueString(v, depth))
		if total+len(p) > maxRenderedLen {
			truncated = true
			return nil
		}
		total += len(p)
		parts = append(parts, p)
		return nil
	})
	out := "[" + strings.Join(parts, ",")
	if truncated {
		out += ",\"…truncated\""
	}
	return out + "]"
}

func renderKVList(buf []byte, depth int) string {
	m := map[string]string{}
	_ = eachField(buf, func(num, wire int, v []byte) error {
		if num == 1 && wire == 2 {
			return decodeKeyValue(v, m, depth)
		}
		return nil
	})
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys) // stable output; protobuf map order is not guaranteed
	parts := make([]string, 0, len(keys))
	total := 0
	for _, k := range keys {
		p := strconv.Quote(k) + ":" + strconv.Quote(m[k])
		if total+len(p) > maxRenderedLen {
			parts = append(parts, "\"…\":\"truncated\"")
			break
		}
		total += len(p)
		parts = append(parts, p)
	}
	return "{" + strings.Join(parts, ",") + "}"
}

// eachField walks a protobuf message, invoking fn for every field with its
// number, wire type, and payload. For varint and fixed fields the payload is
// the raw bytes of the value.
func eachField(buf []byte, fn func(num, wire int, val []byte) error) error {
	for len(buf) > 0 {
		tag, n := binary.Uvarint(buf)
		if n <= 0 {
			return errTruncated
		}
		buf = buf[n:]
		num, wire := int(tag>>3), int(tag&7)
		if num == 0 {
			return fmt.Errorf("otlp: invalid field number 0")
		}
		switch wire {
		case 0: // varint
			_, m := binary.Uvarint(buf)
			if m <= 0 {
				return errTruncated
			}
			if err := fn(num, wire, buf[:m]); err != nil {
				return err
			}
			buf = buf[m:]
		case 1: // fixed64
			if len(buf) < 8 {
				return errTruncated
			}
			if err := fn(num, wire, buf[:8]); err != nil {
				return err
			}
			buf = buf[8:]
		case 2: // length-delimited
			l, m := binary.Uvarint(buf)
			if m <= 0 {
				return errTruncated
			}
			buf = buf[m:]
			if uint64(len(buf)) < l {
				return errTruncated
			}
			if err := fn(num, wire, buf[:l]); err != nil {
				return err
			}
			buf = buf[l:]
		case 5: // fixed32
			if len(buf) < 4 {
				return errTruncated
			}
			if err := fn(num, wire, buf[:4]); err != nil {
				return err
			}
			buf = buf[4:]
		default:
			return fmt.Errorf("otlp: unsupported wire type %d (field %d)", wire, num)
		}
	}
	return nil
}
