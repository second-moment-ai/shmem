package cli

import (
	"context"
	"fmt"
	"os"

	"github.com/second-moment-ai/shmem/internal/ignore"
	"github.com/second-moment-ai/shmem/internal/ignoresync"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/shareclient"
)

// syncIgnoreRules reconciles this machine's .shmemignore files with the
// signed-in account's (see internal/ignoresync). With no remote it does
// nothing. force skips the recheck interval.
func syncIgnoreRules(ctx context.Context, force bool) (ignoresync.Report, error) {
	when := ignoresync.Due
	if force {
		when = ignoresync.Now
	}
	rep, err := ignoresync.Sync(ctx, when)
	if r, ok := shareclient.Remote(); ok {
		err = unreachableError(r.URL, err)
	}
	return rep, err
}

// syncIgnoreBeforeShare sends this machine's .shmemignore edits to the
// server before a share, which the server filters with its copy; an
// edit it can't send blocks the share. A variable so tests can stand in
// for the server.
var syncIgnoreBeforeShare = func(ctx context.Context) error {
	rep, err := ignoresync.BeforeShare(ctx)
	printIgnoreMerge(rep)
	return err
}

// printIgnoreMerge tells the user when a sync merged rule files.
func printIgnoreMerge(rep ignoresync.Report) {
	for _, tag := range rep.Merged {
		fmt.Fprintf(os.Stderr, "note: your %s .shmemignore changed here and on another machine; it now has the rules from both (%s).\n",
			ignoresync.TagLabel(tag), ignore.RuleFilePath(projects.GetShmemRoot(), tag))
	}
}
