// Package ignore provides .shmemignore pattern filtering for fact content.
//
// .shmemignore files use a sed-inspired format with three rule types:
//
//   - Bare pattern: regex that redacts matched text to empty string
//   - s/pattern/replacement/g: sed-style substitution
//   - d/pattern/: drop entire fact if pattern matches
//
// Lines starting with # or empty lines are ignored.
// Rules are applied in order; drop rules short-circuit.
package ignore

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
)

// ErrFactDropped indicates the entire fact should be rejected.
var ErrFactDropped = errors.New("fact dropped by .shmemignore rule")

// RuleKind identifies the type of ignore rule.
type RuleKind int

const (
	// RuleRedact replaces regex matches with empty string.
	RuleRedact RuleKind = iota
	// RuleSubstitute replaces regex matches with a replacement string.
	RuleSubstitute
	// RuleDrop rejects the entire fact if the pattern matches.
	RuleDrop
)

// Rule is a single .shmemignore directive.
type Rule struct {
	Kind    RuleKind
	Pattern *regexp.Regexp
	Replace string // only used for RuleSubstitute
	Raw     string // original line for error messages
}

// Matcher holds a set of compiled rules.
type Matcher struct {
	Rules []Rule
}

// Parse compiles .shmemignore lines into a Matcher.
func Parse(lines []string) (*Matcher, error) {
	var rules []Rule
	for i, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}

		rule, err := parseRule(line)
		if err != nil {
			return nil, fmt.Errorf("line %d: %w", i+1, err)
		}
		rules = append(rules, rule)
	}
	return &Matcher{Rules: rules}, nil
}

// parseRule parses a single .shmemignore line into a Rule.
func parseRule(line string) (Rule, error) {
	// Drop directive: d/pattern/
	if strings.HasPrefix(line, "d/") {
		pat := strings.TrimPrefix(line, "d/")
		pat = strings.TrimSuffix(pat, "/")
		re, err := regexp.Compile(pat)
		if err != nil {
			return Rule{}, fmt.Errorf("invalid drop pattern %q: %w", pat, err)
		}
		return Rule{Kind: RuleDrop, Pattern: re, Raw: line}, nil
	}

	// Substitution directive: s/pattern/replacement/g
	if strings.HasPrefix(line, "s/") {
		parts := splitSed(line)
		if parts == nil {
			return Rule{}, fmt.Errorf("invalid substitution syntax: %s", line)
		}
		re, err := regexp.Compile(parts[0])
		if err != nil {
			return Rule{}, fmt.Errorf("invalid substitution pattern %q: %w", parts[0], err)
		}
		return Rule{Kind: RuleSubstitute, Pattern: re, Replace: parts[1], Raw: line}, nil
	}

	// Bare pattern: redact matches to empty string
	re, err := regexp.Compile(line)
	if err != nil {
		return Rule{}, fmt.Errorf("invalid pattern %q: %w", line, err)
	}
	return Rule{Kind: RuleRedact, Pattern: re, Raw: line}, nil
}

// splitSed parses s/pattern/replacement/g into [pattern, replacement].
// Returns nil if the format is invalid.
func splitSed(line string) []string {
	// Strip leading "s/" and require trailing "/g" or "/"
	rest := line[2:]

	// Find the separator between pattern and replacement.
	// The separator is '/' but we need to handle escaped slashes.
	patEnd := findUnescapedSlash(rest, 0)
	if patEnd < 0 {
		return nil
	}

	pattern := rest[:patEnd]
	remaining := rest[patEnd+1:]

	// remaining should be "replacement/g" or "replacement/"
	replEnd := findUnescapedSlash(remaining, 0)
	if replEnd < 0 {
		return nil
	}

	replacement := remaining[:replEnd]
	// Accept trailing "g" or empty after the final slash
	return []string{pattern, replacement}
}

// findUnescapedSlash finds the first '/' not preceded by '\'.
func findUnescapedSlash(s string, start int) int {
	for i := start; i < len(s); i++ {
		if s[i] == '/' && (i == 0 || s[i-1] != '\\') {
			return i
		}
	}
	return -1
}

// Load reads and parses a .shmemignore file. Returns an empty Matcher if
// the file does not exist.
func Load(path string) (*Matcher, error) {
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return &Matcher{}, nil
		}
		return nil, err
	}
	defer f.Close()

	var lines []string
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		lines = append(lines, scanner.Text())
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}

	return Parse(lines)
}

// shmemRootDir returns ~/.shmem (or $SHMEM_ROOT if set).
func shmemRootDir() string {
	if root := os.Getenv("SHMEM_ROOT"); root != "" {
		return root
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".shmem")
}

// LoadForProjectTag loads and merges .shmemignore rules for facts being
// written under the given project tag. In the unified-memory model, all
// facts share one DB but .shmemignore continues to be scoped per-project
// — different projects (work vs personal, prod vs sandbox) have different
// sensitive-content rules, and that boundary stays load-bearing.
//
// Lookup order (rules concatenated in this order and applied in order by
// matcher.Apply; a drop rule short-circuits):
//
//  1. ~/.shmem/projects/<tag>/.shmemignore   — per-tag rules
//  2. ~/.shmem/.shmemignore                   — global rules
//  3. the built-in credential rules (Builtin) — always
//
// Empty tag → global and built-in rules apply. Missing files at either
// layer are silently treated as no-rules (not an error); the built-in
// rules still apply, so a store without a file is never unfiltered.
//
// The legacy LoadForProject(dbPath) entry point continues to work for
// backward compatibility but is deprecated; new callers should resolve
// the project tag at write time and pass it to LoadForProjectTag.
func LoadForProjectTag(tag string) (*Matcher, error) {
	return LoadForProjectTagIn(shmemRootDir(), tag)
}

// LoadForProjectTagIn is LoadForProjectTag for the shmem root at root,
// for a process serving more than one root (the server: one per account).
func LoadForProjectTagIn(root, tag string) (*Matcher, error) {
	return LoadForTagsIn(root, tag)
}

// LoadForTagsIn merges the per-tag rules of every listed tag (in order,
// duplicates and empty tags skipped), then root's global rules, then the
// built-in rules. Sharing uses it to apply both the rules of the project
// a fact came from and the rules of the project it is shared into.
func LoadForTagsIn(root string, tags ...string) (*Matcher, error) {
	merged := &Matcher{}
	seen := map[string]bool{}
	for _, tag := range tags {
		// A tag that isn't one path component can't name a rule file
		// under root's projects dir; skipping it keeps a stray tag from
		// loading rules from anywhere else. Any other tag (My App,
		// .notes) keeps its rules.
		if tag == "" || seen[tag] || root == "" || !onePathComponent(tag) {
			continue
		}
		seen[tag] = true
		m, err := Load(filepath.Join(root, "projects", tag, ".shmemignore"))
		if err != nil {
			return nil, fmt.Errorf("project .shmemignore (%s): %w", tag, err)
		}
		merged.Rules = append(merged.Rules, m.Rules...)
	}
	if root != "" {
		m, err := Load(filepath.Join(root, ".shmemignore"))
		if err != nil {
			return nil, fmt.Errorf("global .shmemignore: %w", err)
		}
		merged.Rules = append(merged.Rules, m.Rules...)
	}
	merged.Rules = append(merged.Rules, Builtin().Rules...)
	return merged, nil
}

var (
	builtinOnce sync.Once
	builtin     *Matcher
)

// Builtin returns the credential rules compiled into shmem
// (DefaultGlobalRules). The tag loaders append them after the user's
// rules, so a store whose file is missing, stale, or edited still gets
// the current set. Callers that can't load a user's files fall back to
// these alone.
func Builtin() *Matcher {
	builtinOnce.Do(func() {
		m, err := Parse(strings.Split(DefaultGlobalRules, "\n"))
		if err != nil {
			panic(fmt.Sprintf("built-in .shmemignore rules don't parse: %v", err))
		}
		builtin = m
	})
	return builtin
}

// LoadForProject loads and merges .shmemignore files from a project
// DIRECTORY path (not a tag) and the global shmem root.
//
// Deprecated: in the unified-memory model the per-project filesystem
// path is no longer the unit of write isolation — facts are tagged
// instead, and rules live at ~/.shmem/projects/<tag>/.shmemignore. New
// code should call LoadForProjectTag(tag). This entry point is kept
// because it's still useful for the migration tool and any other
// caller that genuinely operates on a directory (not a tag).
func LoadForProject(projectPath string) (*Matcher, error) {
	projectFile := filepath.Join(projectPath, ".shmemignore")
	projMatcher, err := Load(projectFile)
	if err != nil {
		return nil, fmt.Errorf("project .shmemignore: %w", err)
	}

	root := shmemRootDir()
	if root == "" {
		return projMatcher, nil
	}
	globalFile := filepath.Join(root, ".shmemignore")
	globalMatcher, err := Load(globalFile)
	if err != nil {
		return nil, fmt.Errorf("global .shmemignore: %w", err)
	}

	merged := &Matcher{
		Rules: make([]Rule, 0, len(projMatcher.Rules)+len(globalMatcher.Rules)),
	}
	merged.Rules = append(merged.Rules, projMatcher.Rules...)
	merged.Rules = append(merged.Rules, globalMatcher.Rules...)
	return merged, nil
}

// Apply runs all rules against the content. Returns the filtered content,
// or ErrFactDropped if a drop rule matches.
func (m *Matcher) Apply(content string) (string, error) {
	if m == nil || len(m.Rules) == 0 {
		return content, nil
	}

	for _, rule := range m.Rules {
		switch rule.Kind {
		case RuleDrop:
			if rule.Pattern.MatchString(content) {
				return "", ErrFactDropped
			}
		case RuleRedact:
			content = rule.Pattern.ReplaceAllString(content, "")
		case RuleSubstitute:
			content = rule.Pattern.ReplaceAllString(content, rule.Replace)
		}
	}

	return content, nil
}

// DefaultGlobalRules is shmem's built-in credential rule set (see
// Builtin) and the body `shmem ignore install` writes. Substitutions
// are scoped to credential shapes shmem has actually seen leak in real
// use. Substituting rather than dropping keeps surrounding context
// useful — recall still works on tokens around the redacted value.
const DefaultGlobalRules = `# shmem's built-in credential filters. They apply after your own
# .shmemignore rules on every capture and share; there's no need to copy
# them into a file. Substitutes rather than drops so surrounding context
# stays searchable.
# See https://shmem.secondmoment.ai/docs/latest/get-started/#filtering-what-gets-captured-shmemignore

# Anthropic API keys (sk-ant-api03-... and forward-compat variants)
s/sk-ant-[a-z0-9]+-[A-Za-z0-9_-]{60,}/[REDACTED-ANTHROPIC]/g

# OpenAI: modern key shapes (sk-proj-, sk-svcacct-, sk-admin-) + classic.
s/sk-(proj|svcacct|admin|None)-[A-Za-z0-9_-]{40,}/[REDACTED-OPENAI]/g
s/sk-[A-Za-z0-9]{40,}/[REDACTED-OPENAI]/g

# OpenRouter (sk-or-v1-<64 hex>; the hyphens slip past the OpenAI rules)
s/sk-or-v1-[a-f0-9]{64}/[REDACTED-OPENROUTER]/g

# Google / Gemini
s/AIza[A-Za-z0-9_-]{35}/[REDACTED-GOOGLE]/g

# AWS access key IDs, long-term (AKIA) and temporary (ASIA)
s/AKIA[A-Z0-9]{16}/[REDACTED-AWS-KEY-ID]/g
s/(^|[^A-Za-z0-9_]|\\[nrt])ASIA[A-Z0-9]{16}\b/${1}[REDACTED-AWS-KEY-ID]/g

# AWS secret access keys. A bare one is just 40 base64 characters, so only
# the ones named as such: credentials files, env vars, and STS JSON output
s/(?i)((aws_secret_access_key|secretaccesskey)(\\?["'])?\s*[:=]\s*(\\?["'])?)[A-Za-z0-9\/+]{40}/${1}[REDACTED-AWS-SECRET]/g

# GitHub tokens (personal, oauth, user-server, server, refresh) and
# fine-grained personal access tokens
s/gh[posur]_[A-Za-z0-9_]{36,}/[REDACTED-GITHUB]/g
s/github_pat_[A-Za-z0-9_]{60,}/[REDACTED-GITHUB]/g

# Slack tokens (bot, user, legacy app, refresh, rotation refresh, app-level)
s/(xox[abeprs]|xapp)-[A-Za-z0-9-]{10,}/[REDACTED-SLACK]/g

# GitLab personal access tokens
s/glpat-[A-Za-z0-9_-]{20,}/[REDACTED-GITLAB]/g

# Stripe secret and restricted keys, live and test
s/(^|[^A-Za-z0-9_]|\\[nrt])[sr]k_(live|test)_[A-Za-z0-9]{20,}/${1}[REDACTED-STRIPE]/g

# Hugging Face and npm access tokens
s/(^|[^A-Za-z0-9_]|\\[nrt])hf_[A-Za-z0-9]{30,}/${1}[REDACTED-HUGGINGFACE]/g
s/(^|[^A-Za-z0-9_]|\\[nrt])npm_[A-Za-z0-9]{36,}/${1}[REDACTED-NPM]/g

# Private keys (PEM, OpenSSH, PGP). A complete block goes whole; a block
# cut off before its END line loses the header and the base64 lines after
# it. These remove the BEGIN line, so a d/…PRIVATE KEY/ drop rule must sit
# above them to fire
s/-----BEGIN [A-Z0-9 ]*PRIVATE KEY( BLOCK)?-----[\s\S]*?-----END [A-Z0-9 ]*PRIVATE KEY( BLOCK)?-----/[REDACTED-PRIVATE-KEY]/g
s/-----BEGIN [A-Z0-9 ]*PRIVATE KEY( BLOCK)?-----((\s|\\[nr])*[A-Za-z0-9+\/=]{16,})*/[REDACTED-PRIVATE-KEY]/g

# shmem bearer tokens — format sk-<user>-<32 hex>
s/sk-[a-z][a-z0-9]+-[a-f0-9]{32}\b/[REDACTED-SHMEM-BEARER]/g

# Fallback for other providers' sk-<label>-<long token> keys. Runs last, so
# the named shapes above keep their labels
s/(^|[^A-Za-z0-9_]|\\[nrt])sk-[a-z0-9]+-[A-Za-z0-9_]{32,}/${1}[REDACTED-API-KEY]/g

# The rules below find a secret by what surrounds it rather than its own
# shape, so they run after the named ones above and keep those labels.

# JSON Web Tokens (OAuth access and ID tokens): header.payload.signature
s/eyJ[A-Za-z0-9_-]{10,}\.eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]+/[REDACTED-JWT]/g

# Bearer tokens in Authorization headers. The length floor keeps prose
# like "the bearer of" intact
s/(?i)(\bbearer\s+)[A-Za-z0-9._~+\/-]{16,}=*/${1}[REDACTED-BEARER]/g

# OAuth token values in JSON, raw or escaped inside a string
s/(\\?"(refresh_token|access_token)\\?"\s*:\s*\\?")[^"\\]{8,}/${1}[REDACTED-TOKEN]/g

# The password in a URL's userinfo (postgres://user:pass@host); the user
# and host stay searchable
s/([A-Za-z][A-Za-z0-9+.-]*:\/\/[^\s:\/@"']*:)[^\s\/@"']+@/${1}[REDACTED-PASSWORD]@/g
`

// GlobalPath returns the canonical global .shmemignore location. Honors
// SHMEM_ROOT so tests can point it at a tempdir.
func GlobalPath() string {
	return filepath.Join(shmemRootDir(), ".shmemignore")
}

// EnsureGlobalDefault writes StubRules to ~/.shmem/.shmemignore if no
// file exists there yet, and replaces an untouched copy of an older
// shipped default with it (those rules are built in now). A file with
// rules of the user's own is left alone. Returns (created, path, err).
//
// File is written 0600 since it can be customized to contain
// project-specific secret patterns that themselves shouldn't leak.
func EnsureGlobalDefault() (created bool, path string, err error) {
	path = GlobalPath()
	if _, statErr := os.Stat(path); statErr == nil {
		_, err := ReplaceShippedDefault(path)
		return false, path, err
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return false, path, fmt.Errorf("stat %s: %w", path, statErr)
	}
	if err := writeFileAtomic(path, StubRules); err != nil {
		return false, path, fmt.Errorf("write %s: %w", path, err)
	}
	return true, path, nil
}

// ReplaceShippedDefault rewrites the rule file at path as StubRules when
// it is an untouched copy of a shipped default, and reports whether it
// did.
func ReplaceShippedDefault(path string) (bool, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	if Effective(string(data)) == "" || !IsShippedDefault(string(data)) {
		return false, nil
	}
	if err := writeFileAtomic(path, StubRules); err != nil {
		return false, err
	}
	return true, nil
}

// onePathComponent reports whether tag joins under a directory as a
// single entry: not "." or "..", and no separator or NUL.
func onePathComponent(tag string) bool {
	return tag != "." && tag != ".." && !strings.ContainsAny(tag, "/\\\x00")
}
