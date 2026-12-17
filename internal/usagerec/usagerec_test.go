package usagerec

import (
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/qa"
	"github.com/second-moment-ai/shmem/internal/stamps"
	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/types"
	"github.com/second-moment-ai/shmem/internal/usage"
)

// A cited fact's origin comes from who wrote it and where: a teammate's
// citation is another person's, an own fact whose stamp_host is another
// machine is another host's, and one with no stamp_host (or this
// machine's) is this machine's unless another agent wrote it.
func TestCitesOriginFromStampHost(t *testing.T) {
	host := stamps.Host()
	if host == "" {
		t.Skip("the OS reports no hostname")
	}
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	cases := []struct {
		name   string
		meta   map[string]string
		agent  string
		from   string
		origin string
	}{
		{"another machine", map[string]string{types.StampHost: host + "-other"}, "claude-code", "", usage.OriginOtherHost},
		{"this machine", map[string]string{types.StampHost: host}, "claude-code", "", usage.OriginSelf},
		{"no stamp_host", map[string]string{types.StampRepo: "github.com/acme/billing"}, "claude-code", "", usage.OriginSelf},
		{"another agent here", map[string]string{types.StampHost: host}, "codex", "", usage.OriginOtherAgent},
		{"a teammate's", map[string]string{types.StampHost: host + "-other"}, "claude-code", "Taylor", usage.OriginOtherPerson},
	}
	var cites []qa.Citation
	for i, c := range cases {
		id := types.NewFactID()
		if err := st.Add(types.Fact{ID: id, Content: c.name, Source: types.SourceUser, Timestamp: time.Now(),
			CallerAgent: c.agent, Metadata: c.meta}); err != nil {
			t.Fatal(err)
		}
		cites = append(cites, qa.Citation{N: i + 1, FactID: string(id), From: c.from})
	}
	got := Cites(st, cites, "claude-code")
	if len(got) != len(cases) {
		t.Fatalf("got %d cites, want %d", len(got), len(cases))
	}
	for i, c := range cases {
		if got[i].Origin != c.origin {
			t.Errorf("%s: origin %q, want %q", c.name, got[i].Origin, c.origin)
		}
	}
}
