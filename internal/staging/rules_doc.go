package staging

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"slices"

	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/shares"
	yaml "go.yaml.in/yaml/v4"
)

// The rules file as an editable document. Wherever the sharing workspace
// lives (this machine, or an account root on a server), its rules are
// read and written whole, with a version so two editors can't clobber
// each other: a write names the version it was based on and fails if
// the file has changed since.

// ErrRulesConflict is returned by WriteRules when the rules changed
// since the version the write was based on.
var ErrRulesConflict = errors.New("the share rules changed since you read them; fetch them again and reapply your edit")

// RulesDoc is the rules file's content and version.
type RulesDoc struct {
	Content string `json:"content"`
	// Version identifies this content; "" when no rules file exists yet
	// (Content is then the starter template).
	Version string `json:"version"`
	// Customized reports whether the rules are the user's own: the file
	// exists and isn't the starter template shmem writes on first use.
	Customized bool `json:"customized"`
}

// RulesVersion is the version of a rules file's content.
func RulesVersion(content []byte) string {
	sum := sha256.Sum256(content)
	return hex.EncodeToString(sum[:8])
}

// ParseRules parses rules-file content, as LoadRulesConfig does.
func ParseRules(content []byte) (RulesConfig, error) {
	var cfg RulesConfig
	if err := yaml.Unmarshal(content, &cfg); err != nil {
		return cfg, err
	}
	// Nothing can be shared into the default project (it holds the
	// facts in no project), so a rule aimed there could never share.
	// Refused when the rules are written, the earliest it is knowable.
	for _, rt := range cfg.Targets() {
		if err := projects.ShareTargetError(rt.Target); err != nil {
			return cfg, fmt.Errorf("%s: %w", rt.Where, err)
		}
	}
	return cfg, nil
}

// ReadRules returns the rules file under root as a document.
func ReadRules(root string) (RulesDoc, error) {
	data, err := os.ReadFile(RulesPath(root))
	if os.IsNotExist(err) {
		return RulesDoc{Content: DefaultRulesTemplate}, nil
	}
	if err != nil {
		return RulesDoc{}, err
	}
	return RulesDoc{
		Content:    string(data),
		Version:    RulesVersion(data),
		Customized: string(data) != DefaultRulesTemplate,
	}, nil
}

// WriteRules replaces the rules file under root with content, which
// must parse. version is the version the edit was based on ("" for a
// file that didn't exist); a mismatch fails with ErrRulesConflict.
// Returns the new version.
func WriteRules(root, content, version string) (string, error) {
	if _, err := ParseRules([]byte(content)); err != nil {
		return "", fmt.Errorf("invalid share rules: %w", err)
	}
	release := lockRules(root)
	defer release()
	cur, err := ReadRules(root)
	if err != nil {
		return "", err
	}
	if cur.Version != version {
		return "", ErrRulesConflict
	}
	if err := os.MkdirAll(root, 0700); err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(root, ".share-rules-*.yml")
	if err != nil {
		return "", err
	}
	if _, err := tmp.WriteString(content); err != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		return "", err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmp.Name())
		return "", err
	}
	if err := os.Chmod(tmp.Name(), 0600); err != nil {
		os.Remove(tmp.Name())
		return "", err
	}
	if err := os.Rename(tmp.Name(), RulesPath(root)); err != nil {
		os.Remove(tmp.Name())
		return "", err
	}
	return RulesVersion([]byte(content)), nil
}

// ImportDiscards records nominations discarded elsewhere (another
// workspace of the same user) as discarded here, so the same facts are
// never nominated again. Items already present are skipped. Returns how
// many were added.
func ImportDiscards(root string, items []Item) (int, error) {
	ib, err := Open(root)
	if err != nil {
		return 0, err
	}
	defer ib.Close()
	n := 0
	for _, it := range items {
		if len(it.SourceIDs) == 0 {
			continue
		}
		it.ID = ""
		it.Status = StatusDiscarded
		it.DistilledID = ""
		added, err := ib.Add(it)
		if err != nil {
			return n, err
		}
		if !added {
			// The same span is already here for this target, perhaps
			// staged by a scan here: the user's no still applies.
			if added, err = ib.discardSpan(it.SourceIDs, it.Target); err != nil {
				return n, err
			}
		}
		if added {
			n++
		}
	}
	return n, nil
}

// SettleShared marks shared the staged nominations for spans the user
// already shared from another workspace of theirs (standing share
// entries), so a scan here that ran before that history arrived doesn't
// leave them awaiting review. A nomination aimed at a different target
// is left as it is, and so is an unaimed one, unless the share went to
// the default target.
func SettleShared(root string, entries []shares.Entry) (int, error) {
	cfg, err := LoadRulesConfig(root)
	if err != nil {
		return 0, err
	}
	ib, err := Open(root)
	if err != nil {
		return 0, err
	}
	defer ib.Close()
	n := 0
	for _, e := range entries {
		if e.Action != shares.ActionPublish || len(e.SourceIDs) == 0 {
			continue
		}
		// A span share's selector is one of its facts; a distilled
		// share's is the fact distilled from them.
		distilled := e.Selector
		if slices.Contains(e.SourceIDs, e.Selector) {
			distilled = ""
		}
		settled, err := ib.shareSpan(e.SourceIDs, e.Target, cfg.DefaultTarget(), distilled, e.Selector)
		if err != nil {
			return n, err
		}
		if settled {
			n++
		}
	}
	return n, nil
}

// ImportPending records nominations still awaiting the user's review in
// another workspace of theirs, under their own ids, so a draft the user
// was told about keeps its id. A span already here for the same target
// (staged, shared or discarded) is left as it is. Nominations from a
// workspace that never took reads out of its own can hold them, so an
// import reopens that pass (FixReadNominations) for them; until it runs
// again, sharing refuses those built from reads (RefuseReadNomination).
func ImportPending(root string, items []Item) (int, error) {
	ib, err := Open(root)
	if err != nil {
		return 0, err
	}
	defer ib.Close()
	n := 0
	for _, it := range items {
		if len(it.SourceIDs) == 0 {
			continue
		}
		it.Status = StatusStaged
		added, err := ib.Add(it)
		if err != nil {
			return n, err
		}
		if added {
			n++
		}
	}
	if n > 0 {
		if _, err := ib.db.Exec(`DELETE FROM passes WHERE name = ?`, readNominationsPass); err != nil {
			return n, err
		}
	}
	return n, nil
}
