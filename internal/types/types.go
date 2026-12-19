// Package types defines core data types for the shmem memory system.
package types

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
)

// MaxFactSize is the largest fact content accepted anywhere in the
// write path (1MB). The hosted server rejects bigger facts, so local
// writes and the pending queue enforce the same bound — otherwise an
// oversized fact queues locally and retries against the remote forever.
const MaxFactSize = 1 << 20

// ErrFactTooLarge is returned (wrapped) when fact content exceeds
// MaxFactSize. Callers that want to treat oversized facts as a
// deliberate skip rather than a failure match it with errors.Is.
var ErrFactTooLarge = errors.New("fact content too large")

// CheckFactSize validates content against MaxFactSize.
func CheckFactSize(content string) error {
	if len(content) > MaxFactSize {
		return fmt.Errorf("%w: %d bytes (max %d)", ErrFactTooLarge, len(content), MaxFactSize)
	}
	return nil
}

// FactID uniquely identifies a fact.
type FactID string

// NewFactID generates a unique fact ID.
func NewFactID() FactID { return FactID(uuid.NewString()) }

// ValidFactID reports whether s is a well-formed fact id (a UUID).
// Replication accepts client-supplied ids — a fact keeps one id across
// every database it reaches — so the shape must be validated at the
// trust boundary.
func ValidFactID(s string) bool {
	_, err := uuid.Parse(s)
	return err == nil
}

// Source indicates the origin of a fact.
type Source string

const (
	SourceUser    Source = "user"
	SourceLLM     Source = "llm"
	SourceTool    Source = "tool"
	SourceUnknown Source = "unknown"
)

// ParseSource converts a string to a Source, defaulting to SourceUser.
func ParseSource(s string) Source {
	switch Source(s) {
	case SourceUser, SourceLLM, SourceTool, SourceUnknown:
		return Source(s)
	default:
		return SourceUser
	}
}

// Fact is a raw piece of data — either a user input or LLM response.
// Facts are immutable in content once created (can only be deleted, not
// content-edited).
type Fact struct {
	ID          FactID            `json:"id"`
	Content     string            `json:"content"`
	Source      Source            `json:"source"`
	Timestamp   time.Time         `json:"timestamp"`
	CallerUser  string            `json:"caller_user,omitempty"`
	CallerAgent string            `json:"caller_agent,omitempty"`
	Metadata    map[string]string `json:"metadata,omitempty"`

	// Project addresses the fact's membership: on insert, the project
	// to place the fact in ("" or "default" = the default project, no
	// membership row); on read, the fact's PRIMARY membership (its
	// oldest). Projects are sets of facts (membership rows), not a
	// column — a fact can belong to several; this field is the
	// addressing/display convenience for the common single-project case.
	Project string `json:"project,omitempty"`

	// OwnerUser is the canonical owning identity. Locally this equals CallerUser.
	// On the team server, OwnerUser is the authenticated identity (distinct from
	// CallerUser, which records who wrote it — usually the same).
	OwnerUser string `json:"owner_user,omitempty"`

	// RemoteID is the corresponding fact ID on the team server, set after sync push.
	// Empty until the fact has been pushed to a remote.
	RemoteID string `json:"remote_id,omitempty"`

	// DedupKey is a stable client-computed identifier used by the
	// hosted-mode sync path to make replicated inserts idempotent.
	// Same fact pushed twice (retry from the pending queue, or pulled
	// back via list_facts_since after being pushed) is detected via
	// this key and folded into the existing row. Locally it's also
	// used to skip re-importing facts the client has already seen.
	// Empty in pure-local-mode installs.
	DedupKey string `json:"dedup_key,omitempty"`
}

// NewFact creates a new Fact with auto-generated ID and current timestamp.
func NewFact(content string, source Source) Fact {
	return Fact{
		ID:        NewFactID(),
		Content:   content,
		Source:    source,
		Timestamp: time.Now(),
		Metadata:  make(map[string]string),
	}
}

// Person returns the person a fact belongs to: its owner, which is the
// account identity once canonicalized, falling back to the author stamp for
// facts written before owners were stamped. The author stamp is a device of
// that person (you@yourmachine), never a second person, so surfaces that
// name people use this one spelling rather than showing both.
func (f Fact) Person() string {
	if f.OwnerUser != "" {
		return f.OwnerUser
	}
	if f.CallerUser != "" {
		return f.CallerUser
	}
	return f.Metadata["caller_user"]
}

// AuthorStampKey is the metadata key holding the writer's device stamp
// (user@host) when caller_user was canonicalized to an account.
const AuthorStampKey = "author_stamp"

// AuthorAgentKey carries the agent that captured a fact through a sync
// push. The server labels a write with the agent its key names, but one
// device syncs captures from several agents through one key, so a
// replicated write takes caller_agent from this stamp instead. Only sync's
// replicate paths keep stamped keys, so an agent can't set it on add_memory.
const AuthorAgentKey = "author_agent"

// Machine is the machine a fact was written on, from its author stamp
// (user@host), or "" when it doesn't say: an account's email, or a write
// with no device behind it, names no machine.
func (f Fact) Machine() string {
	stamp := f.Metadata[AuthorStampKey]
	if stamp == "" {
		stamp = f.CallerUser
	}
	i := strings.LastIndexByte(stamp, '@')
	if i < 0 || i == len(stamp)-1 {
		return ""
	}
	host := stamp[i+1:]
	// An email's domain is not a machine.
	if strings.Contains(host, ".") {
		return ""
	}
	return host
}

// SizeBytes returns the approximate size of fact content in bytes.
func (f Fact) SizeBytes() int {
	return len(f.Content)
}

// TokenCount returns an estimated token count (chars / 3.5).
func (f Fact) TokenCount() int {
	return EstimateTokens(f.Content)
}

// CallerIdentity is the identity of the MCP caller.
type CallerIdentity struct {
	User  string // e.g., "alice@macbook"
	Agent string // e.g., "claude-code"
}

// RecallResult holds the result of a recall query.
type RecallResult struct {
	Query       string
	Facts       []Fact
	LLMCalls    int
	TokenBudget int // 0 means no budget
	TokensUsed  int
	// Unmatched holds the facts that no index matched, which full-scan
	// recall adds below the matches so a small store is ranked whole
	// (nil when there are none).
	Unmatched map[FactID]bool
}

// TokenUtilization returns the fraction of token budget used (0.0-1.0).
func (r RecallResult) TokenUtilization() float64 {
	if r.TokenBudget <= 0 {
		return 0.0
	}
	return float64(r.TokensUsed) / float64(r.TokenBudget)
}

// EstimateTokens returns an estimated token count using chars/3.5 approximation.
func EstimateTokens(text string) int {
	n := float64(len(text)) / 3.5
	if n < 1 && len(text) > 0 {
		return 1
	}
	return int(n)
}

// ScoredFact pairs a fact ID with a relevance score.
type ScoredFact struct {
	FactID FactID
	Score  float64
}
