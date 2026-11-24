package loginflow

import (
	"fmt"
	"os"
	"sort"
	"strings"

	shsync "github.com/second-moment-ai/shmem/internal/sync"
)

// Upload is what a first sync does with the memory already on this
// machine: memory saved locally before sign-in, often including the
// agent sessions `shmem install` imported. The zero value uploads
// nothing, and it is the default until the person picks: their memory
// goes to an account only when they say so.
//
// Memory left out needs no marking. Facts written before this machine
// had a remote carry no dedup key, and nothing pushes those on its own:
// only a full upload (this one, or `shmem push --all`) or `shmem push
// --stranded`, which lists them and asks first. They stay searchable
// here. Memory written after sign-in syncs as usual, in every project.
type Upload struct {
	All bool // upload all of it
	// Projects uploads only the memory whose primary project (the one a
	// full upload sends it under) is listed.
	Projects []string
}

// Any reports whether u uploads anything.
func (u Upload) Any() bool { return u.All || len(u.Projects) > 0 }

// Args are u as flags to SyncCommand.
func (u Upload) Args() []string {
	if u.All {
		return []string{UploadFlag}
	}
	var args []string
	for _, p := range u.Projects {
		args = append(args, UploadProjectFlag, p)
	}
	return args
}

// UploadProjectFlag makes SyncCommand upload one project's memory;
// repeatable.
const UploadProjectFlag = "--upload-project"

// ProjectLabel names a fact's primary project as the CLI does: the
// default project has no membership row, so its facts carry "".
func ProjectLabel(p string) string {
	if p == "" {
		return "default"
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

// maxListed bounds the projects an upload question lists.
const maxListed = 20

// UploadQuestionText says what memory is on this machine, by project,
// and what uploading it to host means. numbered numbers the projects,
// for a terminal to pick from.
func UploadQuestionText(local []ProjectCount, total int, host string, numbered bool) string {
	var b strings.Builder
	fmt.Fprintf(&b, "This machine already has %s", Count(total, "memory", "memories"))
	if len(local) > 1 {
		fmt.Fprintf(&b, " in %d projects", len(local))
	}
	b.WriteString(", saved before it synced with this account. Some may be past agent sessions shmem install imported.\n")
	for i, p := range local {
		if i == maxListed {
			fmt.Fprintf(&b, "  … and %d more\n", len(local)-maxListed)
			break
		}
		if numbered {
			fmt.Fprintf(&b, "  %3d. %-28s %s\n", i+1, p.Name, shsync.FormatCount(p.N))
		} else {
			fmt.Fprintf(&b, "  - %s: %s\n", p.Name, Count(p.N, "memory", "memories"))
		}
	}
	fmt.Fprintf(&b, "Uploading copies it to your account on %s, where your other machines sync it. Memory not uploaded stays on this machine only. Memory saved from now on syncs either way.", host)
	return b.String()
}

// KeptLine is for memory a first sync left on this machine only.
func KeptLine(n int) string {
	return fmt.Sprintf("  · kept %s on this machine only; to upload later: shmem push --all, or shmem push --all --project <name>", Count(n, "memory", "memories"))
}
