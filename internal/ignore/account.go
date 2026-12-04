package ignore

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// An account's rule files. Signed in, a machine's .shmemignore files
// (global and per-project) are the account's: they sync to the account's
// root on the server, which applies them to the account's shares and
// server-side writes, and every machine keeps a copy for capture. Files
// are read and written whole, with a version so two writers can't
// clobber each other.

// StubRules is the body of a fresh global .shmemignore. The credential
// rules are built in (Builtin), so the file only holds the user's own.
const StubRules = `# Your own .shmemignore rules. shmem's built-in credential filters
# always apply after these (list them: shmem ignore defaults), so add only
# patterns of your own here. Signed in, this file syncs with your account.
# Format: https://shmem.secondmoment.ai/docs/latest/get-started/#filtering-what-gets-captured-shmemignore
`

// ErrRuleFileConflict is returned by WriteRuleFile when the file changed
// since the version the write was based on.
var ErrRuleFileConflict = errors.New("conflict: the .shmemignore file changed since you read it; read it again and reapply your edit")

// RuleFile is one rule file: Tag "" is the global file, otherwise the
// per-project file of that project tag.
type RuleFile struct {
	Tag     string `json:"tag"`
	Content string `json:"content"`
	Version string `json:"version"`
}

var validTag = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]*$`)

// ValidTag reports whether tag can name a per-project rule file ("" is
// the global file).
func ValidTag(tag string) bool {
	return tag == "" || (validTag.MatchString(tag) && !strings.Contains(tag, ".."))
}

// RuleFilePath is where root keeps the rule file for tag.
func RuleFilePath(root, tag string) string {
	if tag == "" {
		return filepath.Join(root, ".shmemignore")
	}
	return filepath.Join(root, "projects", tag, ".shmemignore")
}

// FileVersion is the version of a rule file's content.
func FileVersion(content string) string {
	sum := sha256.Sum256([]byte(content))
	return hex.EncodeToString(sum[:8])
}

// ReadRuleFiles returns the rule files under root that exist: the global
// file, then each project's, by tag.
func ReadRuleFiles(root string) ([]RuleFile, error) {
	var out []RuleFile
	if f, ok, err := readRuleFile(root, ""); err != nil {
		return nil, err
	} else if ok {
		out = append(out, f)
	}
	entries, err := os.ReadDir(filepath.Join(root, "projects"))
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	var tags []string
	for _, e := range entries {
		if e.IsDir() && ValidTag(e.Name()) {
			tags = append(tags, e.Name())
		}
	}
	sort.Strings(tags)
	for _, tag := range tags {
		f, ok, err := readRuleFile(root, tag)
		if err != nil {
			return nil, err
		}
		if ok {
			out = append(out, f)
		}
	}
	return out, nil
}

func readRuleFile(root, tag string) (RuleFile, bool, error) {
	data, err := os.ReadFile(RuleFilePath(root, tag))
	if os.IsNotExist(err) {
		return RuleFile{}, false, nil
	}
	if err != nil {
		return RuleFile{}, false, err
	}
	return RuleFile{Tag: tag, Content: string(data), Version: FileVersion(string(data))}, true, nil
}

// WriteRuleFile replaces root's rule file for tag with content, which
// must parse. version is the version the edit was based on ("" for a
// file that didn't exist); a mismatch fails with ErrRuleFileConflict.
// Blank content removes the file. Returns the new version ("" when
// removed).
func WriteRuleFile(root, tag, content, version string) (string, error) {
	if !ValidTag(tag) {
		return "", fmt.Errorf("invalid project tag %q", tag)
	}
	if _, err := Parse(strings.Split(content, "\n")); err != nil {
		return "", fmt.Errorf("invalid .shmemignore: %w", err)
	}
	release := lockRuleFiles(root)
	defer release()
	cur, _, err := readRuleFile(root, tag)
	if err != nil {
		return "", err
	}
	if cur.Version != version {
		return "", ErrRuleFileConflict
	}
	path := RuleFilePath(root, tag)
	if strings.TrimSpace(content) == "" {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return "", err
		}
		return "", nil
	}
	if err := writeFileAtomic(path, content); err != nil {
		return "", err
	}
	return FileVersion(content), nil
}

// writeFileAtomic writes content to path (0600) through a temp file.
func writeFileAtomic(path, content string) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".shmemignore-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	_, werr := tmp.WriteString(content)
	cerr := tmp.Close()
	if werr == nil {
		werr = cerr
	}
	if werr == nil {
		werr = os.Chmod(name, 0600)
	}
	if werr == nil {
		werr = os.Rename(name, path)
	}
	if werr != nil {
		os.Remove(name)
	}
	return werr
}

// Effective is a rule file's rules alone: trimmed rule lines, without
// comments or blank lines. Two files with the same Effective content
// filter identically.
func Effective(content string) string {
	var lines []string
	for _, l := range strings.Split(content, "\n") {
		l = strings.TrimSpace(l)
		if l != "" && !strings.HasPrefix(l, "#") {
			lines = append(lines, l)
		}
	}
	return strings.Join(lines, "\n")
}

// shippedDefaults holds the sha256 of Effective(DefaultGlobalRules) for
// every version shmem has shipped. A file matching one is an untouched
// copy of the defaults: its rules are all built in now, so it holds
// nothing of the user's. When DefaultGlobalRules changes, add the new
// hash here (TestShippedDefaultsIncludesCurrent enforces it).
var shippedDefaults = map[string]bool{
	"8f82534e1b6782aa400225bb41c1b26716f03b0318a74ab7629f402e57f1b133": true, // first shipped defaults
	"28c31c1d2c2999fd27d5cd9646bbfe26ca144bdc022a5ae15d6d9ffe1dd323b4": true, // + OpenRouter, GitHub fine-grained, AWS temporary, Slack, private keys
	"e2ec16a3bb084122455f14cac47dc53efba1fb4c1a6322398ad2344e592b5924": true, // + Stripe, GitLab, Hugging Face, npm, AWS secrets, JWTs, bearer and OAuth tokens, URL passwords
}

// IsShippedDefault reports whether content is an untouched copy of a
// default rules file shmem has written.
func IsShippedDefault(content string) bool {
	sum := sha256.Sum256([]byte(Effective(content)))
	return shippedDefaults[hex.EncodeToString(sum[:])]
}

// UserRules is content's rules that are the user's own: Effective, or ""
// for an untouched copy of the shipped defaults.
func UserRules(content string) string {
	if IsShippedDefault(content) {
		return ""
	}
	return Effective(content)
}

// MergeRuleFiles merges two versions of a rule file: base's text, then
// every rule line of other that base doesn't have. For a filter, keeping
// every rule from both sides is the safe merge.
func MergeRuleFiles(base, other string) string {
	have := map[string]bool{}
	for _, l := range strings.Split(Effective(base), "\n") {
		have[l] = true
	}
	var add []string
	for _, l := range strings.Split(UserRules(other), "\n") {
		if l != "" && !have[l] {
			have[l] = true
			add = append(add, l)
		}
	}
	if len(add) == 0 {
		return base
	}
	out := base
	if out != "" && !strings.HasSuffix(out, "\n") {
		out += "\n"
	}
	return out + "# merged from your other machines\n" + strings.Join(add, "\n") + "\n"
}
