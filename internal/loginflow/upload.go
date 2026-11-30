package loginflow

import (
	"fmt"
	"io"
	"os"
	"sort"
	"strings"

	"github.com/second-moment-ai/shmem/internal/projects"
	shsync "github.com/second-moment-ai/shmem/internal/sync"
)

// SyncChoice is which of this machine's projects sync with the account,
// chosen at a first sync with it (login asks). A project that syncs
// uploads its memory now and keeps syncing. One that doesn't is marked
// local-only on this machine (projects.SetLocalOnly): its memory stays
// here, what is here now and what is saved later. A project first used
// after the choice syncs, as every project does unless marked.
//
// The zero value syncs nothing. Until the person chooses, a first sync
// holds every project here local-only (Commit), so nothing reaches the
// account they haven't agreed to, not even a hook's write while the
// question waits.
type SyncChoice struct {
	All      bool     // every project here syncs
	Projects []string // or only these
}

// Syncs reports whether c lets project sync.
func (c SyncChoice) Syncs(project string) bool {
	if c.All {
		return true
	}
	for _, p := range c.Projects {
		if p == project {
			return true
		}
	}
	return false
}

// ProjectLabel names a fact's primary project as the CLI does: the
// default project has no membership row, so its facts carry "".
func ProjectLabel(p string) string {
	if p == "" {
		return projects.DefaultProject
	}
	return p
}

// ProjectCount is one project's share of this machine's memory.
type ProjectCount struct {
	Name string
	N    int
}

// LocalProjects counts this machine's own memories (the ones
// LocalMemories counts) by primary project, largest first.
func LocalProjects(account string) ([]ProjectCount, int, error) {
	s, err := openStore()
	if os.IsNotExist(err) {
		return nil, 0, nil
	}
	if err != nil {
		return nil, 0, err
	}
	defer s.Close()
	facts, err := s.All()
	if err != nil {
		return nil, 0, err
	}
	stamp := os.Getenv("SHMEM_CALLER_USER")
	counts := map[string]int{}
	total := 0
	for _, f := range facts {
		if shsync.UploadableFact(f, account, stamp) {
			counts[ProjectLabel(f.Project)]++
			total++
		}
	}
	out := make([]ProjectCount, 0, len(counts))
	for name, n := range counts {
		out = append(out, ProjectCount{name, n})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].N != out[j].N {
			return out[i].N > out[j].N
		}
		return out[i].Name < out[j].Name
	})
	return out, total, nil
}

// holdLocal marks every project with memory here local-only, at a first
// sync, until the person chooses which sync (ApplySyncChoice).
func holdLocal(account string, warn io.Writer) {
	local, _, err := LocalProjects(account)
	if err != nil {
		fmt.Fprintf(warn, "warning: holding this machine's projects until you choose which sync: %v\n", err)
		return
	}
	for _, p := range local {
		if err := projects.SetLocalOnly(p.Name, true); err != nil {
			fmt.Fprintf(warn, "warning: holding project %q until you choose: %v\n", p.Name, err)
		}
	}
}

// ApplySyncChoice applies c to the projects with memory here: the ones
// it syncs lose the local-only mark, the rest keep it. It returns both
// sets, largest first.
func ApplySyncChoice(account string, c SyncChoice) (synced, kept []ProjectCount, err error) {
	local, _, err := LocalProjects(account)
	if err != nil {
		return nil, nil, err
	}
	for _, p := range local {
		on := !c.Syncs(p.Name)
		if err := projects.SetLocalOnly(p.Name, on); err != nil {
			return synced, kept, err
		}
		if on {
			kept = append(kept, p)
		} else {
			synced = append(synced, p)
		}
	}
	return synced, kept, nil
}

// Sum is how many memories ps hold.
func Sum(ps []ProjectCount) int {
	n := 0
	for _, p := range ps {
		n += p.N
	}
	return n
}

// SyncQuestionText lists this machine's projects and says what syncing
// one with the account on host means. numbered numbers them, for a
// terminal to pick from.
func SyncQuestionText(local []ProjectCount, total int, host string, numbered bool) string {
	var b strings.Builder
	fmt.Fprintf(&b, "This machine has %s", Count(total, "memory", "memories"))
	if len(local) > 1 {
		fmt.Fprintf(&b, " in %d projects", len(local))
	}
	b.WriteString(" from before it synced with this account. Some may be past agent sessions shmem install imported.\n")
	for i, p := range local {
		name := p.Name
		if name == projects.DefaultProject {
			name += " (memory saved outside a project)"
		}
		if numbered {
			fmt.Fprintf(&b, "  %3d. %-40s %s\n", i+1, name, shsync.FormatCount(p.N))
		} else {
			fmt.Fprintf(&b, "  - %s: %s\n", name, Count(p.N, "memory", "memories"))
		}
	}
	fmt.Fprintf(&b, "Choose which projects sync with your account on %s. A project that syncs uploads its memory and keeps syncing, so your other machines get it. One that doesn't stays on this machine only: nothing in it uploads, now or later. Projects you start using later sync.", host)
	return b.String()
}

// LocalOnlyLine names the projects a first sync kept on this machine.
func LocalOnlyLine(kept []ProjectCount) string {
	names := make([]string, len(kept))
	for i, p := range kept {
		names[i] = p.Name
	}
	return fmt.Sprintf("  · kept on this machine only: %s (%s). To sync one later: shmem admin project sync <name>",
		strings.Join(names, ", "), Count(Sum(kept), "memory", "memories"))
}
