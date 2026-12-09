package servermain

import (
	"testing"

	"github.com/second-moment-ai/shmem/internal/store"
)

// SHMEM_RANK_BUILDS sets the background build limit; a value that is not
// a count of 0 or more keeps the default.
func TestApplyRankBuilds(t *testing.T) {
	t.Cleanup(func() { store.SetRankBackgroundBuilds(1) })
	for _, c := range []struct {
		env  string
		want int
	}{{"", 1}, {"0", 0}, {" 2 ", 2}, {"-1", 1}, {"many", 1}} {
		store.SetRankBackgroundBuilds(1)
		t.Setenv(rankBuildsEnv, c.env)
		applyRankBuilds()
		if got := store.RankBackgroundBuilds(); got != c.want {
			t.Errorf("%s=%q: limit %d, want %d", rankBuildsEnv, c.env, got, c.want)
		}
	}
}
