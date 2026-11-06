package dashboard

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestInsightCache_StaysInsideCache(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "cache", "insights")
	c := &insightCache{root: root}
	ci := cachedInsight{GeneratedAt: time.Now().UTC().Format(time.RFC3339), Content: "x"}

	// Valid names and "" keep their plain paths, so existing caches survive.
	for project, want := range map[string]string{"": "decisions-7.json", "my-project": "my-project/decisions-7.json"} {
		if p, _ := c.path(project, "decisions", 7); p != filepath.Join(root, want) {
			t.Errorf("path(%q) = %q, want %q", project, p, filepath.Join(root, want))
		}
	}

	// Any other stored tag still caches, but under the cache root.
	for _, project := range []string{"", "my-project", "MyApp", "my_app", "../../escape", "/abs", "a/b", "..", strings.Repeat("x", 300)} {
		if err := c.Set(project, "decisions", 7, ci); err != nil {
			t.Fatalf("Set(%q): %v", project, err)
		}
		if _, ok := c.Get(project, "decisions", 7, time.Hour); !ok {
			t.Errorf("Get(%q) missed after Set", project)
		}
		if p, _ := c.path(project, "decisions", 7); !strings.HasPrefix(p, root+string(filepath.Separator)) {
			t.Errorf("path(%q) = %q, outside the cache", project, p)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "escape")); !os.IsNotExist(err) {
		t.Errorf("a file was written outside the cache: %v", err)
	}
}
