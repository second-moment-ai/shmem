package loginflow

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/second-moment-ai/shmem/internal/login"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/remotes"
	"github.com/second-moment-ai/shmem/internal/scope"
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
func ProjectLabel(p string) string { return projects.DisplayName(p) }

// ProjectCount is one project's share of this machine's memory.
type ProjectCount struct {
	Name string
	N    int
}

// LocalProjects counts this machine's own memories (the ones
// LocalMemories counts) by primary project, largest first. On a scoped
// machine (internal/scope) only the projects on its list count: the
// rest never sync, so there is nothing to choose about them. A fact whose
// row can't be read (an odd timestamp) is left out rather than failing
// the count, as a full upload leaves it out.
func LocalProjects(account string) ([]ProjectCount, int, error) {
	return localProjects(account, false)
}

// localProjects is LocalProjects, counting the projects off a scoped
// machine's list too when unlisted is set.
func localProjects(account string, unlisted bool) ([]ProjectCount, int, error) {
	s, err := openStore()
	if os.IsNotExist(err) {
		return nil, 0, nil
	}
	if err != nil {
		return nil, 0, err
	}
	defer s.Close()
	facts, _, err := s.AllReadable()
	if err != nil {
		return nil, 0, err
	}
	stamp := os.Getenv("SHMEM_CALLER_USER")
	counts := map[string]int{}
	total := 0
	local := scope.LoadLocal()
	for _, f := range facts {
		if shsync.UploadableFact(f, account, stamp) && (unlisted || !local.Unlisted(f.Project)) {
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
// sync with the account at url, until the person chooses which sync
// (ApplySyncChoice), and records that the choice is pending
// (PendingChoice), so it can still be made if this sign-in's question
// goes unanswered.
func holdLocal(account, url string, warn io.Writer) {
	local, _, err := LocalProjects(account)
	if err != nil {
		fmt.Fprintf(warn, "warning: holding this machine's projects until you choose which sync: %v\n", err)
		return
	}
	if len(local) == 0 {
		return
	}
	for _, p := range local {
		if err := projects.SetLocalOnly(p.Name, true); err != nil {
			fmt.Fprintf(warn, "warning: holding project %q until you choose: %v\n", p.Name, err)
		}
	}
	if err := writePending(pendingChoice{URL: url, Account: account}); err != nil {
		fmt.Fprintf(warn, "warning: recording that this machine's projects wait for your choice: %v\n", err)
	}
}

// pendingChoice is a first sync whose choice of projects hasn't been
// made: the account it was for, on the server at URL.
type pendingChoice struct {
	URL     string `json:"url"`
	Account string `json:"account,omitempty"`
}

func pendingPath() string {
	return filepath.Join(projects.GetShmemRoot(), ".sync", "choice-pending.json")
}

func writePending(p pendingChoice) error {
	path := pendingPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	data, err := json.Marshal(p)
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o600)
}

func clearPending() { _ = os.Remove(pendingPath()) }

// PendingChoice reports a first sync still waiting for the person's
// choice of projects on the server this machine syncs with now, as the
// Result to answer it with (ApplySyncChoice; not a first sync any more,
// so its catch-up resumes). Until it is made, this machine's projects
// are held local-only, and nothing in them syncs.
func PendingChoice() (*Result, bool) {
	data, err := os.ReadFile(pendingPath())
	if err != nil {
		return nil, false
	}
	var p pendingChoice
	if json.Unmarshal(data, &p) != nil || p.URL == "" {
		return nil, false
	}
	s, err := remotes.Load()
	if err != nil {
		return nil, false
	}
	r, ok := s.DefaultRemote()
	if !ok || r.URL != p.URL {
		return nil, false
	}
	return &Result{Account: p.Account, Name: r.Name, URL: r.URL, Host: login.HostOf(r.URL)}, true
}

// PendingChoiceNotice is a sentence saying a first sync's choice of
// projects is still pending ("" when it isn't), ending with how to make
// it: how.
func PendingChoiceNotice(how string) string {
	if _, ok := PendingChoice(); !ok {
		return ""
	}
	return "None of this machine's projects sync with your shmem account yet: no one has chosen which should, so memory saved here stays here. To choose: " + how
}

// ApplySyncChoice applies c to the projects with memory here: the ones
// it syncs lose the local-only mark, the rest keep it. It returns both
// sets, largest first.
func ApplySyncChoice(account string, c SyncChoice) (synced, kept []ProjectCount, err error) {
	// Every project, not only the listed ones: a hold placed before the
	// machine was scoped (or before a project left its list) is released
	// here, or it would stand as a local-only mark nobody chose. The
	// list keeps an unlisted project on this machine either way.
	local, _, err := localProjects(account, true)
	if err != nil {
		return nil, nil, err
	}
	defer clearPending()
	stays := scope.LoadLocal()
	for _, p := range local {
		if stays.Unlisted(p.Name) {
			if err := projects.SetLocalOnly(p.Name, false); err != nil {
				return synced, kept, err
			}
			continue
		}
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

// MaxListed is how many projects a sync question lists with counts and
// numbers; the rest are named on one line, so every project is still
// shown, and are picked by name.
const MaxListed = 15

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
		if i == MaxListed {
			rest := make([]string, 0, len(local)-MaxListed)
			for _, q := range local[MaxListed:] {
				rest = append(rest, q.Name)
			}
			pick := ""
			if numbered {
				pick = " (pick these by name)"
			}
			fmt.Fprintf(&b, "  … and %d more, smaller ones%s: %s\n", len(rest), pick, strings.Join(rest, ", "))
			break
		}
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
	fmt.Fprintf(&b, "Choose which projects sync with your account on %s. A project that syncs uploads its memory and keeps syncing, so your other machines get it. One that doesn't stays on this machine only: nothing in it uploads, now or later. ", host)
	if scope.Load().Scoped {
		b.WriteString("Projects you add later with shmem init sync; memory outside the projects you've added stays on this machine.")
	} else {
		b.WriteString("Projects you start using later sync.")
	}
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
