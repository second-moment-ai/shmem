package staging

import (
	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/types"
)

// homeProjects sets each fact's Project to the project it lives in
// rather than a space it was shared into. A fact's project is its oldest
// membership, so a fact shared before it was placed in its own project
// reads as the share's target, whose rules aim nothing from it: its
// moments are held with no target. Such a fact takes its oldest
// membership outside the share targets instead. A fact with no such
// membership keeps its project (it may live there, and no project's
// rules are known to be its own), as does one whose project has rules,
// a mode or a target of its own: that project is a source as well as a
// target, and its rules are the fact's.
func homeProjects(dbPath string, facts []types.Fact, cfg RulesConfig) error {
	targets := map[string]bool{cfg.DefaultTarget(): true}
	for _, t := range cfg.Targets() {
		targets[t.Target] = true
	}
	for _, p := range cfg.Projects {
		if len(p.Rules) > 0 || p.Mode != "" || p.Target != "" {
			delete(targets, p.Project) // a source in its own right
		}
	}
	var shared []int
	for i, f := range facts {
		if f.Project != "" && targets[f.Project] {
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
		for _, m := range ms {
			if !targets[m.Project] {
				facts[i].Project = m.Project
				break
			}
		}
	}
	return nil
}
