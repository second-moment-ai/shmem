package mcpserver

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"reflect"
	"sort"
	"strconv"
	"strings"

	"github.com/second-moment-ai/shmem/internal/ops"
	"github.com/second-moment-ai/shmem/internal/types"
)

// The HTTP API: every operation in the registry, served the same way. An
// operation declares its route, kind and types; this file does the rest,
// for all of them: bearer authentication, CORS for the web apps the
// server names, input decoding, the status for each error code, and the
// JSON response.

// AllowedOriginsEnv names the web apps whose pages may call the API from
// a browser: a comma-separated list of origins, such as
// https://app.shmem.secondmoment.ai. The API takes bearer tokens only and
// never reads cookies, so CORS here decides only which pages may read its
// answers. Unset, no page on another origin may.
const AllowedOriginsEnv = "SHMEM_API_ALLOWED_ORIGINS"

// allowedOrigins parses AllowedOriginsEnv into a set of origins, ignoring
// (and logging) entries that aren't an http(s) origin.
func allowedOrigins() map[string]bool {
	set := map[string]bool{}
	for _, raw := range strings.Split(os.Getenv(AllowedOriginsEnv), ",") {
		raw = strings.TrimSuffix(strings.TrimSpace(raw), "/")
		if raw == "" {
			continue
		}
		u, err := url.Parse(raw)
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.Path != "" || u.RawQuery != "" || u.User != nil ||
			strings.ContainsAny(u.Hostname(), "*%[]") {
			log.Printf("WARNING: ignoring %q in %s: it must be an origin such as https://app.example.com", raw, AllowedOriginsEnv)
			continue
		}
		// A browser's Origin leaves out the scheme's default port.
		host := strings.ToLower(u.Host)
		if port := u.Port(); (u.Scheme == "https" && port == "443") || (u.Scheme == "http" && port == "80") {
			host = strings.ToLower(u.Hostname())
		}
		set[u.Scheme+"://"+host] = true
	}
	return set
}

// withCORS lets the pages of an allowed origin call h from a browser. It
// answers their preflight itself, before authentication (a preflight
// carries no token), and marks every answer, errors and 401s included,
// readable by them. Other origins get no CORS headers, so a browser
// keeps the answer from their pages.
func withCORS(allowed map[string]bool, methods string, h http.Handler) http.Handler {
	if len(allowed) == 0 {
		return h
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hdr := w.Header()
		hdr.Add("Vary", "Origin")
		origin := r.Header.Get("Origin")
		if !allowed[strings.ToLower(origin)] {
			h.ServeHTTP(w, r)
			return
		}
		hdr.Set("Access-Control-Allow-Origin", origin)
		if r.Method == http.MethodOptions && r.Header.Get("Access-Control-Request-Method") != "" {
			hdr.Set("Access-Control-Allow-Methods", methods)
			hdr.Set("Access-Control-Allow-Headers", "Authorization, Content-Type")
			hdr.Set("Access-Control-Max-Age", "7200")
			w.WriteHeader(http.StatusNoContent)
			return
		}
		// So a page can back off on a 503 and see why a token failed.
		hdr.Set("Access-Control-Expose-Headers", "Retry-After, WWW-Authenticate")
		h.ServeHTTP(w, r)
	})
}

// apiMethods lists every method an operation route uses, for a preflight's
// Access-Control-Allow-Methods.
func apiMethods() string {
	seen := map[string]bool{http.MethodHead: true}
	for _, op := range operations.All() {
		seen[op.Describe().HTTP.Method] = true
	}
	methods := make([]string, 0, len(seen))
	for m := range seen {
		methods = append(methods, m)
	}
	sort.Strings(methods)
	return strings.Join(methods, ", ")
}

// maxBodyBytes bounds a request body: room for the largest fact
// (types.MaxFactSize) even if JSON escapes every byte (\uXXXX, six
// bytes each), plus the envelope. An operation's own checks, such as the
// fact size, then decide, as they do over MCP.
const maxBodyBytes = 6*types.MaxFactSize + 64<<10

// apiRoutes is the HTTP API: one route per operation, each behind bearer
// (the server's own token check), and a JSON 404 for any other path under
// /v1. Every route, the 404 included, answers CORS for the allowed
// origins; a preflight's OPTIONS lands on the /v1/ catch-all, since
// operation routes name their method.
func apiRoutes(bearer func(http.Handler) http.Handler) map[string]http.Handler {
	allowed, methods := allowedOrigins(), apiMethods()
	routes := map[string]http.Handler{}
	for _, op := range operations.All() {
		routes[op.Describe().HTTP.Pattern()] = withCORS(allowed, methods, bearer(serveOp(op)))
	}
	routes["/v1/"] = withCORS(allowed, methods, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeOpError(w, ops.Errorf(ops.NotFound, "no such API route"))
	}))
	return routes
}

// serveOp serves one operation over HTTP.
func serveOp(op ops.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c := requestCaller(r)
		out, err := op.Serve(r.Context(), c, func(in any) error { return decodeInput(r, in) })
		if err != nil {
			writeOpError(w, classify(err))
			return
		}
		writeOpResult(w, out)
	})
}

// writeOpResult answers with an operation's output as JSON.
func writeOpResult(w http.ResponseWriter, out any) {
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("Cache-Control", "private, no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	json.NewEncoder(w).Encode(out)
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

// setField parses raw into a string, bool or integer field. raw is
// already decoded: the query parser and ServeMux's path values each
// unescape once, and a second pass would mangle a literal percent sign.
func setField(field reflect.Value, raw string) error {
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
