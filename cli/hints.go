package cli

import (
	"fmt"
	"io"
	"sort"

	"github.com/second-moment-ai/shmem/internal/config"
	"github.com/second-moment-ai/shmem/internal/projects"
)

// printOtherProjectsHint writes a short block suggesting other projects that
// have memories, for when the currently-resolved project is empty.
//
// `counts` is the folded tag → fact-count map (projects.FoldCounts of
// Store.FactCountsByProject()). `current` is the currently-resolved project
// name (suppressed from the list). `limit` caps how many alternatives are
// shown. Quiet no-op if no other projects have facts.
func printOtherProjectsHint(w io.Writer, counts map[string]int, current string, limit int) {
	type entry struct {
		name  string
		count int
	}
	var candidates []entry
	for name, c := range counts {
		if name == current {
			continue
		}
		// Another account's shared space can be read but not
		// switched to, so it is no project to suggest.
		if c == 0 || projects.IsSharedSpace(name) {
			continue
		}
		candidates = append(candidates, entry{name: name, count: c})
	}
	if len(candidates) == 0 {
		return
	}

	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].count != candidates[j].count {
			return candidates[i].count > candidates[j].count
		}
		return candidates[i].name < candidates[j].name
	})
	if len(candidates) > limit {
		candidates = candidates[:limit]
	}

	fmt.Fprintln(w)
	fmt.Fprintln(w, "Other projects with memories:")
	for _, c := range candidates {
		fmt.Fprintf(w, "  SHMEM_DEFAULT_PROJECT=%s shmem ask \"...\"   (%d facts)\n", c.name, c.count)
	}
	fmt.Fprintln(w)
	fmt.Fprintln(w, "List all: shmem admin project list")
}

// printLegacyMigrationHint warns when the resolved store is empty *and* legacy
// per-project databases are still on disk under ~/.shmem/projects/. That pair
// is the signature of an install that predates the unified-DB change: the
// binary moved forward and the data did not.
//
// Both halves matter. An empty store on its own is the normal state for a new
// install, and legacy dirs on their own mean the data was already consolidated
// — neither should nag. Callers must pass the store's fact count, not the
// result count, so a query that simply matched nothing stays quiet.
//
// The in-place migration was removed once the pre-v0.1.33 (2026-04-30) layout
// aged out. The detection stays: the failure this prevents is reading an empty
// store as data loss, and that is worse than carrying twenty lines.
func printLegacyMigrationHint(w io.Writer, factCount int) {
	if factCount != 0 || !projects.HasLegacyPerProjectDBs() {
		return
	}
	fmt.Fprintln(w)
	fmt.Fprintf(w, "Found databases from a pre-v0.1.33 shmem under %s/.\n", config.RootLabel("projects"))
	fmt.Fprintln(w, "Your facts are still there, but this version cannot read that layout")
	fmt.Fprintln(w, "and the in-place migration has been removed. Start fresh, or open an")
	fmt.Fprintln(w, "issue and we will get your data across.")
}

// printPostImportOrientation prints the post-import "what do I have, now what?"
// block. It orients the user to the projects that just got imported into
// rather than gaslighting them about an empty current-directory project.
//
// `counts` is the unified-DB project tag → fact-count map (post-import, after
// memDB.Save()), as Store.FactCountsByProject returns it: facts in no project
// under "". `imported` is the per-project newly-imported fact count from
// this import run (project → new fact count, dupes excluded). `current` is
// the project the user's cwd / env resolves to. Both maps are folded here
// (projects.FoldCounts), so facts in no project are listed as "default".
//
// Behavior:
//   - If `imported` is non-empty and the user's cwd does NOT resolve to one of
//     the imported projects, lead with "Imported into:" listing (descending by
//     count) and a runnable `SHMEM_DEFAULT_PROJECT=... shmem ask` line for the
//     top project. This is the multi-project case where the original "Current
//     directory resolves to project: default (0 facts)" line was misleading.
//   - If `imported` is empty (nothing new was written), or the user's cwd
//     already lives in the largest imported project, fall back to printing
//     the current-directory resolution and the legacy "other projects" hint.
func printPostImportOrientation(w io.Writer, counts map[string]int, imported map[string]int, current string) {
	counts = projects.FoldCounts(counts)
	imported = projects.FoldCounts(imported)
	current = projects.DisplayName(current)
	currentCount := counts[current]

	// Sort imported projects by newly-imported count, descending; ties broken
	// by name for stable output.
	type importedEntry struct {
		name     string
		newCount int
	}
	var importedList []importedEntry
	for name, n := range imported {
		if n == 0 {
			continue
		}
		importedList = append(importedList, importedEntry{name: name, newCount: n})
	}
	sort.Slice(importedList, func(i, j int) bool {
		if importedList[i].newCount != importedList[j].newCount {
			return importedList[i].newCount > importedList[j].newCount
		}
		return importedList[i].name < importedList[j].name
	})

	// Case 1: at least one project got facts AND the user's cwd does NOT
	// resolve to that project. The "Current directory resolves to default
	// (0 facts)" line is misleading here — orient to the imported set.
	currentIsImported := imported[current] > 0
	if len(importedList) > 0 && !currentIsImported {
		fmt.Fprintln(w)
		if len(importedList) == 1 {
			e := importedList[0]
			fmt.Fprintf(w, "Imported into project %s (%d facts total).\n", e.name, counts[e.name])
		} else {
			fmt.Fprintln(w, "Imported into projects:")
			for _, e := range importedList {
				fmt.Fprintf(w, "  %s  (+%d new, %d total)\n", e.name, e.newCount, counts[e.name])
			}
		}

		// Suggest the next command for the biggest imported project. Mention
		// cwd resolution as a small follow-up so the user understands why
		// they didn't land in one of those projects automatically. We use
		// SHMEM_DEFAULT_PROJECT (not the deprecated SHMEM_PROJECT) so the
		// suggestion doesn't immediately trip the deprecation warning the
		// shmem CLI emits when SHMEM_PROJECT is set.
		top := importedList[0].name
		fmt.Fprintln(w)
		fmt.Fprintf(w, "Query the largest:  SHMEM_DEFAULT_PROJECT=%s shmem ask \"...\"\n", top)
		if current != top {
			fmt.Fprintf(w, "(Your current directory resolves to project %q with %d facts.)\n",
				current, currentCount)
		}
		return
	}

	// Case 2: nothing new imported, or the user's cwd matches the imported
	// project. Show current-dir resolution and fall back to the legacy
	// "other projects with memories" hint.
	fmt.Fprintf(w, "\nCurrent directory resolves to project: %s (%d facts)\n", current, currentCount)
	if currentCount == 0 {
		printOtherProjectsHint(w, counts, current, 3)
	}
}

// legacyDirsNotice returns the `shmem admin status` notice for an install that
// still has pre-v0.1.33 per-project databases on disk, or "" when there are
// none. factCount is the unified store's fact count.
//
// Neither branch claims the legacy facts are also in the unified store,
// because nothing can establish that any more. HasLegacyPerProjectDBs only
// proves the files exist; a non-empty unified DB proves some facts are there,
// not that THESE facts are. The in-place migration used to make that claim
// safe — `--remove-sources` renamed the sources only after a dedup-verified
// copy — and it is gone. Deleting the dirs is irreversible, so the non-empty
// case says we cannot tell rather than that removal is safe.
func legacyDirsNotice(factCount int) string {
	if !projects.HasLegacyPerProjectDBs() {
		return ""
	}
	if factCount == 0 {
		return "Notice: databases from a pre-v0.1.33 shmem detected under\n" +
			"        " + config.RootLabel("projects") + "/, and the unified DB is empty. Those facts\n" +
			"        are still on disk, but this version cannot read that layout.\n" +
			"        Start fresh, or open an issue to recover them."
	}
	return "Notice: databases from a pre-v0.1.33 shmem are still on disk under\n" +
		"        " + config.RootLabel("projects") + "/. This version cannot read that layout, and\n" +
		"        cannot tell whether their contents are also in your current\n" +
		"        store. Check before removing them — it cannot be undone."
}

// plural picks the singular or plural form for n. Lives here rather than in a
// command file because 35 call sites across the CLI's user-facing output use
// it; it previously sat in admin_clean.go and was orphaned when that command
// was removed.
func plural(n int, singular, pluralForm string) string {
	if n == 1 {
		return singular
	}
	return pluralForm
}
