package db

import (
	"testing"

	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/types"
)

// An injected turn that an older capture stored as source=user must not get
// the user boost; the person's own words still do.
func TestFTSKeywordIndex_IsUserSkipsInjectedTurns(t *testing.T) {
	f := &ftsKeywordIndex{}
	cases := []struct {
		hit  store.KeywordHit
		want bool
	}{
		{store.KeywordHit{Source: types.SourceUser, Content: "use B for the cache"}, true},
		{store.KeywordHit{Source: types.SourceUser, Content: "why did <agent-message> leak?"}, true},
		{store.KeywordHit{Source: types.SourceLLM, Content: "[user] use B"}, true},
		{store.KeywordHit{Source: types.SourceLLM, Content: "use B"}, false},
		{store.KeywordHit{Source: types.SourceUser, Content: `<agent-message from="w1">tests pass</agent-message>`}, false},
		{store.KeywordHit{Source: types.SourceUser, Content: "Another Claude session sent a message:\n<agent-message from=\"x\">done"}, false},
		{store.KeywordHit{Source: types.SourceUser, Content: "<task-notification>\n<task-id>1</task-id></task-notification>"}, false},
	}
	for _, c := range cases {
		if got := f.isUser(c.hit); got != c.want {
			t.Errorf("isUser(%s, %q) = %v, want %v", c.hit.Source, c.hit.Content, got, c.want)
		}
	}
}
