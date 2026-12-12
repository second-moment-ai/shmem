package mcpserver

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"strconv"
	"strings"

	"github.com/second-moment-ai/shmem/internal/ops"
	"github.com/second-moment-ai/shmem/internal/types"
)

// The HTTP API: every operation in the registry, served the same way. An
// operation declares its route, kind and types; this file does the rest,
// for all of them: authentication (withAPIAuth), the cross-site check on
// a browser session's requests other than GET and HEAD, input decoding,
// the status for each error
// code, and the JSON response.

// RequestHeader is the header a browser page sends with every write it
// makes with its session. A page on another site can't set it without a
// CORS preflight, which this server never grants, so requiring it stops
// cross-site requests riding a signed-in browser's cookie.
const RequestHeader = "X-Shmem-Request"

// maxBodyBytes bounds a request body: room for the largest fact
// (types.MaxFactSize) even if JSON escapes every byte (\uXXXX, six
// bytes each), plus the envelope. An operation's own checks, such as the
// fact size, then decide, as they do over MCP.
const maxBodyBytes = 6*types.MaxFactSize + 64<<10

// apiRoutes is the HTTP API: one route per operation, each behind
// withAPIAuth (bearer, the server's own check), and a JSON 404 for any
// other path under /v1.
func apiRoutes(bearer func(http.Handler) http.Handler) map[string]http.Handler {
	routes := map[string]http.Handler{}
	for _, op := range operations.All() {
		routes[op.Describe().HTTP.Pattern()] = withAPIAuth(bearer, serveOp(op))
	}
	routes["/v1/"] = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeOpError(w, ops.Errorf(ops.NotFound, "no such API route"))
	})
	return routes
}

// serveOp serves one operation over HTTP.
func serveOp(op ops.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c := requestCaller(r)
		// Any session request that isn't GET or HEAD gets the cross-site
		// check, read or write: a read served on POST (ask, recall)
		// still runs, and spends, under the victim's session.
		if c.Session && r.Method != http.MethodGet && r.Method != http.MethodHead {
			if err := checkSameSite(r); err != nil {
				writeOpError(w, err)
				return
			}
		}
		out, err := op.Serve(r.Context(), c, func(in any) error { return decodeInput(r, in) })
		if err != nil {
			writeOpError(w, classify(err))
			return
		}
		h := w.Header()
		h.Set("Content-Type", "application/json")
		h.Set("Cache-Control", "private, no-store")
		h.Set("X-Content-Type-Options", "nosniff")
		json.NewEncoder(w).Encode(out)
	})
}

// checkSameSite refuses a browser session's request unless it carries
// RequestHeader and, where the browser names one, comes from this
// server's own origin.
func checkSameSite(r *http.Request) error {
	if r.Header.Get(RequestHeader) == "" {
		return ops.Errorf(ops.Forbidden, "a browser session's requests other than GET must come from this server's own pages (missing %s)", RequestHeader)
	}
	if origin := r.Header.Get("Origin"); origin != "" {
		if base := publicBaseURL(); base != "" && !strings.EqualFold(strings.TrimSuffix(origin, "/"), base) {
			return ops.Errorf(ops.Forbidden, "a browser session's requests other than GET must come from this server's own pages (origin %s)", origin)
		}
	}
	return nil
}

// writeOpError answers with err's status and {"error": {"code", "message"}}.
func writeOpError(w http.ResponseWriter, err error) {
	code := ops.CodeOf(err)
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	if code == ops.Unavailable {
		h.Set("Retry-After", "30")
	}
	w.WriteHeader(code.Status())
	json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"code": string(code), "message": err.Error()}})
}

// decodeInput fills the struct in points to from r: the JSON body for a
// method that carries one, then each field tagged path:"name" from the
// path and query:"name" from the query string.
func decodeInput(r *http.Request, in any) error {
	if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Body != nil {
		body, err := io.ReadAll(io.LimitReader(r.Body, maxBodyBytes+1))
		if err != nil {
			return err
		}
		if len(body) > maxBodyBytes {
			return errors.New("request body too large")
		}
		if len(strings.TrimSpace(string(body))) > 0 {
			dec := json.NewDecoder(strings.NewReader(string(body)))
			dec.DisallowUnknownFields()
			if err := dec.Decode(in); err != nil {
				return fmt.Errorf("request body: %w", err)
			}
		}
	}
	v := reflect.ValueOf(in).Elem()
	if v.Kind() != reflect.Struct {
		return nil
	}
	query := r.URL.Query()
	t := v.Type()
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		var raw string
		var set bool
		if name := f.Tag.Get("path"); name != "" {
			raw, set = r.PathValue(name), true
		} else if name := f.Tag.Get("query"); name != "" {
			if _, ok := query[name]; ok {
				raw, set = query.Get(name), true
			}
		}
		if !set {
			continue
		}
		if err := setField(v.Field(i), raw); err != nil {
			return fmt.Errorf("%s: %w", f.Name, err)
		}
	}
	return nil
}

// setField parses raw into a string, bool or integer field.
func setField(field reflect.Value, raw string) error {
	raw, _ = url.PathUnescape(raw)
	switch field.Kind() {
	case reflect.String:
		field.SetString(raw)
	case reflect.Bool:
		b, err := strconv.ParseBool(raw)
		if err != nil {
			return err
		}
		field.SetBool(b)
	case reflect.Int, reflect.Int64, reflect.Int32:
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			return err
		}
		field.SetInt(n)
	default:
		return fmt.Errorf("unsupported field type %s", field.Kind())
	}
	return nil
}
