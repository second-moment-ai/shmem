// Package ops defines shmem's operations: the one set of things a client
// can do on a shmem server, each with a typed input and output. Every
// transport is an adapter over the same operations. MCP tools (agents,
// and the shmem CLI) call them and render their results for a model; the
// HTTP API (/v1) serves them to programs and web pages as JSON. Business
// logic lives in an operation's Run, never in an adapter, so the
// transports can't drift apart.
//
// What differs between transports is what each adapter adds: MCP adds
// model-facing descriptions, paging and notices; HTTP adds status codes,
// input decoding, caching headers and cross-site request checks. Who the
// caller is, and what they may do, is decided before Run, from the
// credential the transport carried (see Caller).
package ops

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"sync"
)

// Kind says whether an operation changes anything. Transports gate on it:
// a browser session may run a Write only past a cross-site request check.
type Kind int

const (
	// Read changes nothing and may be repeated freely.
	Read Kind = iota
	// Write changes state: what's stored, shared, or staged.
	Write
)

func (k Kind) String() string {
	if k == Write {
		return "write"
	}
	return "read"
}

// Caller is who runs an operation, as the transport authenticated them.
type Caller struct {
	// User is the account; Root its data root on the server.
	User, Root string
	// Agent labels the client (claude-code, web, …), stamped on what the
	// operation writes.
	Agent string
	// Session is true for a browser session rather than a bearer token.
	Session bool
}

// Route is where an operation lives in the HTTP API: a method and a path
// in net/http's pattern syntax, under /v1 (e.g. "GET", "/v1/facts/{id}").
type Route struct {
	Method, Path string
}

// Pattern is the route as a net/http ServeMux pattern.
func (r Route) Pattern() string { return r.Method + " " + r.Path }

// Info describes an operation, whatever its types.
type Info struct {
	// Name is the operation's stable name, noun.verb ("facts.get").
	Name string
	// Summary is one line on what it does, for API docs.
	Summary string
	Kind    Kind
	HTTP    Route
}

// Op is one operation with its input and output types. In's fields say
// where HTTP finds them: a `path:"name"` tag reads a path value, a
// `query:"name"` tag a query parameter, and any other field the JSON
// body (by its `json` tag). Out is encoded as the JSON response.
type Op[In, Out any] struct {
	Info
	Run func(ctx context.Context, c Caller, in In) (Out, error)
}

// Handler is an operation with its types erased, for a transport that
// serves every operation the same way.
type Handler interface {
	Describe() Info
	// Serve decodes the input with decode, runs the operation, and
	// returns its output.
	Serve(ctx context.Context, c Caller, decode func(in any) error) (any, error)
}

// Describe returns the operation's Info.
func (o *Op[In, Out]) Describe() Info { return o.Info }

// Serve implements Handler.
func (o *Op[In, Out]) Serve(ctx context.Context, c Caller, decode func(any) error) (any, error) {
	var in In
	if err := decode(&in); err != nil {
		return nil, Errorf(Invalid, "%v", err)
	}
	return o.Run(ctx, c, in)
}

// Registry is the set of operations a server offers.
type Registry struct {
	mu  sync.Mutex
	ops map[string]Handler
}

// Add registers op. Names and HTTP routes must be unique.
func (r *Registry) Add(op Handler) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.ops == nil {
		r.ops = map[string]Handler{}
	}
	info := op.Describe()
	if _, dup := r.ops[info.Name]; dup {
		panic("ops: duplicate operation " + info.Name)
	}
	for _, other := range r.ops {
		if other.Describe().HTTP == info.HTTP {
			panic("ops: " + info.Name + " and " + other.Describe().Name + " share the route " + info.HTTP.Pattern())
		}
	}
	r.ops[info.Name] = op
}

// All returns every operation, by name.
func (r *Registry) All() []Handler {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]Handler, 0, len(r.ops))
	for _, op := range r.ops {
		out = append(out, op)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Describe().Name < out[j].Describe().Name })
	return out
}

// Code classifies an operation's failure the same way for every
// transport: HTTP maps it to a status, MCP reports the message.
type Code string

const (
	// Invalid: the input is malformed or contradictory.
	Invalid Code = "invalid"
	// Unauthenticated: no credential, or one that isn't accepted.
	Unauthenticated Code = "unauthenticated"
	// Forbidden: the caller may not do this, here or with this credential.
	Forbidden Code = "forbidden"
	// NotFound: it doesn't exist, or the caller can't see it; the two
	// read the same, so an id never reveals that something exists.
	NotFound Code = "not_found"
	// Conflict: the state doesn't allow it now (already done, superseded).
	Conflict Code = "conflict"
	// Unavailable: the server can't serve this now, or is configured not
	// to (sharing turned off, a dependency unreachable).
	Unavailable Code = "unavailable"
	// Internal: anything not classified.
	Internal Code = "internal"
)

// Status is the HTTP status for code.
func (c Code) Status() int {
	switch c {
	case Invalid:
		return http.StatusBadRequest
	case Unauthenticated:
		return http.StatusUnauthorized
	case Forbidden:
		return http.StatusForbidden
	case NotFound:
		return http.StatusNotFound
	case Conflict:
		return http.StatusConflict
	case Unavailable:
		return http.StatusServiceUnavailable
	}
	return http.StatusInternalServerError
}

// Error is an operation's failure: a code and a message for people.
type Error struct {
	Code    Code
	Message string
	// Err is the cause, if any, for errors.Is and errors.As.
	Err error
}

func (e *Error) Error() string { return e.Message }

func (e *Error) Unwrap() error { return e.Err }

// Errorf returns an Error with code and a formatted message.
func Errorf(code Code, format string, args ...any) *Error {
	err := fmt.Errorf(format, args...)
	return &Error{Code: code, Message: err.Error(), Err: errors.Unwrap(err)}
}

// Wrap classifies err with code, keeping its message and its chain.
func Wrap(code Code, err error) *Error {
	return &Error{Code: code, Message: err.Error(), Err: err}
}

// CodeOf is err's code: its own when it is (or wraps) an Error, else
// Internal.
func CodeOf(err error) Code {
	var e *Error
	if errors.As(err, &e) {
		return e.Code
	}
	return Internal
}
