package staging

import (
	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/types"
)

// homeProjects sets each fact's Project to the project it lives in
// rather than a space it was shared into. A fact's project is its oldest
// membership, so a fact that was shared before it had a project of its
// own (captured outside any project, or placed in one later) reads as
// the share's target. The rules aimed from that space are a target's,
// not a source's: its moments come out with no target, or under the
// wrong project's rules. Such a fact takes its oldest membership outside
// the rules' targets instead, or no project when it has none.
func homeProjects(dbPath string, facts []types.Fact, cfg RulesConfig) error {
	targets := map[string]bool{}
	for _, t := range cfg.Targets() {
		targets[t.Target] = true
	}
	var shared []int
	for i, f := range facts {
		if targets[f.Project] {
			shared = append(shared, i)
		}
	}
	if len(shared) == 0 {
		return nil
	}
	memDB, err := db.Open(dbPath, llm.NewMockLLM(), nil)
	if err != nil {
		return err
	}
	defer memDB.Close()
	for _, i := range shared {
		ms, err := memDB.Store.MembershipsOf(facts[i].ID)
		if err != nil {
			return err
		}
		home := ""
		for _, m := range ms {
			if !targets[m.Project] {
				home = m.Project
				break
			}
		}
		facts[i].Project = home
	}
	return nil
}
