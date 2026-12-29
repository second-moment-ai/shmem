// Package remotes manages the configured remote shmem servers (issue
// #119). Each remote is a (name, URL, bearer token) tuple persisted at
// ~/.shmem/remotes.json. One remote is marked as default; the sync
// orchestrator reads from it unless a CLI flag overrides.
//
// Storage shape:
//
//	{
//	  "version": 1,
//	  "default": "origin",
//	  "remotes": {
//	    "origin": {"url": "...", "token": "...", "added_at": "..."}
//	  }
//	}
//
// File mode 0600, parent dir 0700. Concurrent writers are serialized
// via an exclusive flock on remotes.json.lock — same pattern as the
// permissions package uses for groups.json.
package remotes

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/second-moment-ai/shmem/internal/login"
)

const fileVersion = 1

// Errors
var (
	ErrInvalidName   = errors.New("invalid remote name")
	ErrInvalidURL    = errors.New("invalid remote URL")
	ErrInvalidToken  = errors.New("invalid remote token")
	ErrNotFound      = errors.New("remote not found")
	ErrAlreadyExists = errors.New("remote already exists")
	ErrNoDefault     = errors.New("no default remote configured")
)

// nameRe — lowercase alphanumeric + hyphens, like project names.
var nameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*[a-z0-9]$|^[a-z0-9]$`)

// Remote is a single configured remote.
type Remote struct {
	Name    string    `json:"-"` // populated from map key on Load
	URL     string    `json:"url"`
	Token   string    `json:"token"`
	AddedAt time.Time `json:"added_at"`

	// Session is set for a remote signed in with `shmem login`. Token
	// is then a short-lived access token, renewed from the session as
	// it expires; present it through Bearer, never directly.
	Session *Session `json:"session,omitempty"`

	// Answers has questions asked on this machine answered by this
	// server, with its LLM: it offered to at sign-in, or the person chose
	// it (`shmem install --provider account`).
	Answers bool `json:"answers,omitempty"`
}

// Store is the in-memory view of remotes.json. Mutations should go
// through the package-level helpers (Add, Remove, SetDefault) which
// take the file lock; loading and inspecting a Store directly is
// fine for read-only use.
type Store struct {
	Version int               `json:"version"`
	Default string            `json:"default,omitempty"`
	Remotes map[string]Remote `json:"remotes"`
}

// Path returns the canonical remotes.json path. Honors SHMEM_ROOT to
// keep tests hermetic (no real home dir writes).
func Path() string {
	return filepath.Join(shmemRoot(), "remotes.json")
}

func shmemRoot() string {
	if root := os.Getenv("SHMEM_ROOT"); root != "" {
		return root
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".shmem")
}

// Load reads remotes.json. A missing file is not an error — returns
// an empty Store so first-time callers don't need to special-case.
func Load() (*Store, error) {
	path := Path()
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return &Store{Version: fileVersion, Remotes: map[string]Remote{}}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read remotes.json: %w", err)
	}
	var s Store
	if err := json.Unmarshal(data, &s); err != nil {
		return nil, fmt.Errorf("parse remotes.json: %w", err)
	}
	if s.Remotes == nil {
		s.Remotes = map[string]Remote{}
	}
	// Populate Name field from map keys so callers don't have to.
	for k, r := range s.Remotes {
		r.Name = k
		s.Remotes[k] = r
	}
	return &s, nil
}

// save writes the store to disk atomically. Always called with the
// file lock held by the package-level mutators.
func (s *Store) save() error {
	path := Path()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return fmt.Errorf("create remotes dir: %w", err)
	}
	s.Version = fileVersion
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal remotes.json: %w", err)
	}
	// Atomic write: temp file + rename. Permissions baked at create time
	// via O_CREATE | 0600.
	tmp, err := os.CreateTemp(filepath.Dir(path), ".remotes.json.tmp.*")
	if err != nil {
		return fmt.Errorf("create temp file: %w", err)
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(tmpPath)
		return fmt.Errorf("write temp file: %w", err)
	}
	if err := tmp.Chmod(0600); err != nil {
		tmp.Close()
		os.Remove(tmpPath)
		return fmt.Errorf("chmod temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpPath)
		return fmt.Errorf("close temp file: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		os.Remove(tmpPath)
		return fmt.Errorf("rename remotes.json: %w", err)
	}
	return nil
}

// Get returns a named remote. Empty name resolves to the default.
func (s *Store) Get(name string) (Remote, bool) {
	if name == "" {
		name = s.Default
	}
	if name == "" {
		return Remote{}, false
	}
	r, ok := s.Remotes[name]
	return r, ok
}

// DefaultRemote returns the configured default, or false if none set.
func (s *Store) DefaultRemote() (Remote, bool) {
	if s.Default == "" {
		return Remote{}, false
	}
	r, ok := s.Remotes[s.Default]
	return r, ok
}

// List returns all remotes sorted by name. Stable order so CLI output
// matches across runs.
func (s *Store) List() []Remote {
	out := make([]Remote, 0, len(s.Remotes))
	for _, r := range s.Remotes {
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// CheckURL refuses a remote URL a token can't safely be sent to: every
// remote receives a bearer token, so it must be https, except on a
// loopback host (localhost, 127.0.0.1, ::1) for local development.
//
// A server on a private network without TLS is a choice an operator can
// make knowingly: SHMEM_ALLOW_HTTP_REMOTE=1 lets a token go to plain http
// anywhere. It is off by default because the token, and every memory
// synced with it, crosses that connection in the clear.
func CheckURL(raw string) error {
	if _, err := login.Origin(raw); err != nil {
		if os.Getenv("SHMEM_ALLOW_HTTP_REMOTE") == "1" && strings.HasPrefix(strings.ToLower(raw), "http://") {
			if u, perr := url.Parse(raw); perr == nil && u.Host != "" {
				return nil
			}
		}
		return fmt.Errorf("%w: %q: a remote receives your token, so its URL must use https (plain http only for localhost, 127.0.0.1 or ::1, or anywhere with SHMEM_ALLOW_HTTP_REMOTE=1 on a network you trust)", ErrInvalidURL, raw)
	}
	return nil
}

// Add registers a new remote. First remote added becomes the default
// automatically — most users only ever have one, and forcing a
// separate set-default step is friction without benefit.
func Add(name, url, token string) error {
	if err := ValidateName(name); err != nil {
		return err
	}
	if url == "" {
		return fmt.Errorf("%w: URL is required", ErrInvalidURL)
	}
	if token == "" {
		return fmt.Errorf("%w: token is required", ErrInvalidToken)
	}
	if err := CheckURL(url); err != nil {
		return err
	}
	return withLock(func() error {
		s, err := Load()
		if err != nil {
			return err
		}
		if _, exists := s.Remotes[name]; exists {
			return fmt.Errorf("%w: %q", ErrAlreadyExists, name)
		}
		s.Remotes[name] = Remote{
			Name:    name,
			URL:     url,
			Token:   token,
			AddedAt: time.Now().UTC(),
		}
		if s.Default == "" {
			s.Default = name
		}
		return s.save()
	})
}

// Put registers r under r.Name, replacing any remote of that name (an
// existing one keeps its added_at), and makes it the default when there
// is none.
func Put(r Remote) error {
	_, _, err := Swap(r)
	return err
}

// Swap is Put that also returns the remote it replaced, read under the
// same lock. Sign-in uses it: the copy on disk is the only current one,
// since hooks rotate a session's refresh token as they renew it.
func Swap(r Remote) (prev Remote, replaced bool, err error) {
	if err := ValidateName(r.Name); err != nil {
		return Remote{}, false, err
	}
	if r.URL == "" {
		return Remote{}, false, fmt.Errorf("%w: URL is required", ErrInvalidURL)
	}
	if r.Token == "" {
		return Remote{}, false, fmt.Errorf("%w: token is required", ErrInvalidToken)
	}
	if err := CheckURL(r.URL); err != nil {
		return Remote{}, false, err
	}
	err = withLock(func() error {
		s, err := Load()
		if err != nil {
			return err
		}
		prev, replaced = s.Remotes[r.Name]
		if replaced && !prev.AddedAt.IsZero() {
			r.AddedAt = prev.AddedAt
		} else if r.AddedAt.IsZero() {
			r.AddedAt = time.Now().UTC()
		}
		if replaced && prev.URL == r.URL && prev.Answers {
			r.Answers = true // the person's choice outlives a new sign-in
		}
		s.Remotes[r.Name] = r
		if s.Default == "" {
			s.Default = r.Name
		}
		return s.save()
	})
	return prev, replaced, err
}

// SetAnswers sets whether the named remote answers this machine's questions
// (Remote.Answers).
func SetAnswers(name string, on bool) error {
	return withLock(func() error {
		s, err := Load()
		if err != nil {
			return err
		}
		r, exists := s.Remotes[name]
		if !exists {
			return fmt.Errorf("%w: %q", ErrNotFound, name)
		}
		r.Answers = on
		s.Remotes[name] = r
		return s.save()
	})
}

// SetToken replaces the bearer token of an existing remote in place,
// keeping its URL, added_at and default status. A remote signed in
// with `shmem login` stops renewing from its session: the new token is
// used as given until it is replaced again, and the caller should end
// the session of the remote it returns. Apps that hand shmem a
// short-lived key per session install each new one this way.
func SetToken(name, token string) (prev Remote, err error) {
	if err := ValidateName(name); err != nil {
		return Remote{}, err
	}
	if token == "" {
		return Remote{}, fmt.Errorf("%w: token is required", ErrInvalidToken)
	}
	err = withLock(func() error {
		s, err := Load()
		if err != nil {
			return err
		}
		r, exists := s.Remotes[name]
		if !exists {
			return fmt.Errorf("%w: %q", ErrNotFound, name)
		}
		if err := CheckURL(r.URL); err != nil {
			return err
		}
		prev = r
		r.Token = token
		r.Session = nil
		s.Remotes[name] = r
		return s.save()
	})
	return prev, err
}

// Remove deletes a remote. If it was the default and others remain,
// promotes the lexically-first remaining remote to default — beats
// silently leaving the system in a no-default state.
func Remove(name string) error {
	_, err := Take(name)
	return err
}

// Take is Remove that also returns the remote it removed, read under
// the same lock, so a caller can end that remote's current session.
func Take(name string) (Remote, error) {
	if err := ValidateName(name); err != nil {
		return Remote{}, err
	}
	var taken Remote
	err := withLock(func() error {
		s, err := Load()
		if err != nil {
			return err
		}
		r, exists := s.Remotes[name]
		if !exists {
			return fmt.Errorf("%w: %q", ErrNotFound, name)
		}
		taken = r
		delete(s.Remotes, name)
		if s.Default == name {
			s.Default = ""
			if len(s.Remotes) > 0 {
				names := make([]string, 0, len(s.Remotes))
				for k := range s.Remotes {
					names = append(names, k)
				}
				sort.Strings(names)
				s.Default = names[0]
			}
		}
		return s.save()
	})
	return taken, err
}

// SetDefault changes which remote is the default.
func SetDefault(name string) error {
	if err := ValidateName(name); err != nil {
		return err
	}
	return withLock(func() error {
		s, err := Load()
		if err != nil {
			return err
		}
		if _, exists := s.Remotes[name]; !exists {
			return fmt.Errorf("%w: %q", ErrNotFound, name)
		}
		s.Default = name
		return s.save()
	})
}

// ValidateName enforces the same shape as project names.
func ValidateName(name string) error {
	if name == "" {
		return fmt.Errorf("%w: name cannot be empty", ErrInvalidName)
	}
	if len(name) > 64 {
		return fmt.Errorf("%w: name cannot exceed 64 characters", ErrInvalidName)
	}
	if !nameRe.MatchString(name) {
		return fmt.Errorf("%w: must be lowercase alphanumeric with hyphens: %q", ErrInvalidName, name)
	}
	return nil
}

// RedactedToken returns the token with the middle masked. Used by CLI
// list output so the full token doesn't end up in shell history /
// terminal scrollback.
// A signed-in remote shows its state instead: its token is a
// short-lived access token, not something to copy anywhere.
func (r Remote) RedactedToken() string {
	if r.SignedOut() {
		return "(signed out: run `shmem login`)"
	}
	if r.Session != nil {
		return "(signed in)"
	}
	t := r.Token
	if len(t) <= 12 {
		return "****"
	}
	return t[:8] + "…" + t[len(t)-4:]
}
