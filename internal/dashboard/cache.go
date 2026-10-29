package dashboard

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/second-moment-ai/shmem/internal/projects"
)

type insightCache struct {
	root string
}

type cachedInsight struct {
	GeneratedAt string  `json:"generated_at"`
	Content     string  `json:"content"`
	FactCount   int     `json:"fact_count"`
	SynthesisMs float64 `json:"synthesis_ms"`
}

func newInsightCache() *insightCache {
	root := filepath.Join(projects.GetShmemRoot(), "cache", "insights")
	os.MkdirAll(root, 0700)
	return &insightCache{root: root}
}

// path returns where an insight is cached. project comes from the request
// body and can be any stored tag, so a tag that isn't a valid project name
// gets a hashed directory instead ("_" can't start a valid name, so the two
// never collide); "" and valid names keep their plain directories.
func (c *insightCache) path(project, section string, days int) (string, bool) {
	dir := project
	if project != "" && projects.ValidateProjectName(project) != nil {
		sum := sha256.Sum256([]byte(project))
		dir = "_" + hex.EncodeToString(sum[:])
	}
	p := filepath.Join(c.root, dir, fmt.Sprintf("%s-%d.json", section, days))
	if !strings.HasPrefix(p, c.root+string(filepath.Separator)) {
		return "", false
	}
	return p, true
}

// Get returns a cached insight if it exists and is within the TTL.
func (c *insightCache) Get(project, section string, days int, ttl time.Duration) (*cachedInsight, bool) {
	p, ok := c.path(project, section, days)
	if !ok {
		return nil, false
	}
	data, err := os.ReadFile(p)
	if err != nil {
		return nil, false
	}
	var ci cachedInsight
	if json.Unmarshal(data, &ci) != nil {
		return nil, false
	}
	generated, err := time.Parse(time.RFC3339, ci.GeneratedAt)
	if err != nil {
		return nil, false
	}
	if time.Since(generated) > ttl {
		return nil, false
	}
	return &ci, true
}

// Set writes a cached insight to disk.
func (c *insightCache) Set(project, section string, days int, ci cachedInsight) error {
	p, ok := c.path(project, section, days)
	if !ok {
		return fmt.Errorf("insight cache: invalid project name %q", project)
	}
	os.MkdirAll(filepath.Dir(p), 0700)
	data, err := json.Marshal(ci)
	if err != nil {
		return err
	}
	return os.WriteFile(p, data, 0600)
}

// insightTTL returns the cache TTL for a given day range.
func insightTTL(days int) time.Duration {
	switch {
	case days <= 7:
		return 1 * time.Hour
	case days <= 30:
		return 6 * time.Hour
	default:
		return 24 * time.Hour
	}
}
