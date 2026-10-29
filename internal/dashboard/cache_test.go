package dashboard

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestInsightCache_RejectsProjectOutsideCache(t *testing.T) {
	dir := t.TempDir()
	c := &insightCache{root: filepath.Join(dir, "cache", "insights")}
	ci := cachedInsight{GeneratedAt: time.Now().UTC().Format(time.RFC3339), Content: "x"}

	for _, project := range []string{"../../escape", "/abs", "a/b", "..", "Upper"} {
		if err := c.Set(project, "decisions", 7, ci); err == nil {
			t.Errorf("Set(%q) succeeded, want an error", project)
		}
		if _, ok := c.Get(project, "decisions", 7, time.Hour); ok {
			t.Errorf("Get(%q) hit", project)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "escape")); !os.IsNotExist(err) {
		t.Errorf("a file was written outside the cache: %v", err)
	}

	for _, project := range []string{"", "my-project"} {
		if err := c.Set(project, "decisions", 7, ci); err != nil {
			t.Fatalf("Set(%q): %v", project, err)
		}
		if _, ok := c.Get(project, "decisions", 7, time.Hour); !ok {
			t.Errorf("Get(%q) missed after Set", project)
		}
	}
}
