package dashboard

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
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

func (c *insightCache) path(project, section string, days int) string {
	return filepath.Join(c.root, project, fmt.Sprintf("%s-%d.json", section, days))
}

// Get returns a cached insight if it exists and is within the TTL.
func (c *insightCache) Get(project, section string, days int, ttl time.Duration) (*cachedInsight, bool) {
	data, err := os.ReadFile(c.path(project, section, days))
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
	p := c.path(project, section, days)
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
