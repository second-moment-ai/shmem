package mcpserver

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/loginflow"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/remotes"
	"github.com/second-moment-ai/shmem/internal/types"
	"github.com/second-moment-ai/shmem/serverauth/oidcauth/oidctest"
)

// seedLocal gives the client memories written before sign-in, n to each
// named project.
func seedLocal(t *testing.T, perProject map[string]int) {
	t.Helper()
	memDB, err := db.Open(projects.GetActiveDBPath(), llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer memDB.Close()
	for project, n := range perProject {
		for i := 0; i < n; i++ {
			if _, err := memDB.InsertFact(types.Fact{
				ID: types.NewFactID(), Content: project + " memory " + string(rune('a'+i)),
				Source: types.SourceUser, Timestamp: time.Now().Add(-time.Duration(i+1) * time.Hour),
				CallerUser: "dana@laptop", Project: project,
			}); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// signInWithMemory signs the tool in on a machine holding memory, and
// returns the sign-in's answer.
func signInWithMemory(t *testing.T) (got string, spawned *[]bool) {
	t.Helper()
	iss := oidctest.New(t)
	signInServer(t, iss)
	seedLocal(t, map[string]int{"work": 2, "old-job": 3})
	spawned = loginTool(t, false)
	iss.SignInBrowser("dana@example.com")
	return loginState.call(context.Background(), loginInput{}), spawned
}

// A first sign-in through the tool syncs none of the machine's projects
// on its own: it starts the download, holds every project here
// local-only, and hands the agent the question.
func TestLoginTool_AsksWhichProjectsSync(t *testing.T) {
	got, spawned := signInWithMemory(t)
	mustContain(t, "sign-in", got,
		"✓ signed in as dana@example.com",
		"This machine has 5 memories in 2 projects",
		"  - old-job: 3 memories\n  - work: 2 memories",
		"Ask the user which of these projects should sync",
		"sync_projects")
	if strings.Contains(got, "uploading") {
		t.Errorf("the sign-in says it's uploading before anyone answered:\n%s", got)
	}
	if len(*spawned) != 1 || !(*spawned)[0] || spawnedUploads[0] {
		t.Errorf("detached syncs = %v uploading %v, want one first sync uploading nothing", *spawned, spawnedUploads)
	}
	if l := projects.LocalOnlyProjects(); len(l) != 2 {
		t.Errorf("local-only while the question waits = %v; want both projects held", l)
	}
}

func TestLoginTool_SyncAnswers(t *testing.T) {
	for _, tc := range []struct {
		name      string
		in        loginInput
		want      []string
		upload    bool
		localOnly []string
	}{
		{"all", loginInput{Sync: "all"}, []string{"✓ uploading 5 memories from this machine, in the background"}, true, nil},
		{"none", loginInput{Sync: "none"}, []string{"· kept on this machine only: old-job, work (5 memories)"}, false, []string{"old-job", "work"}},
		{"projects", loginInput{SyncProjects: []string{"work"}},
			[]string{"✓ uploading 2 memories from this machine, in the background", "· kept on this machine only: old-job (3 memories)"},
			true, []string{"old-job"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			signInWithMemory(t)
			got := loginState.call(context.Background(), tc.in)
			mustContain(t, "answer", got, tc.want...)
			uploads := spawnedUploads[1:]
			if tc.upload != (len(uploads) == 1 && uploads[0]) || len(uploads) > 1 {
				t.Errorf("uploads = %v, want upload=%v", uploads, tc.upload)
			}
			if l := projects.LocalOnlyProjects(); !slices.Equal(l, tc.localOnly) {
				t.Errorf("local-only = %v, want %v", l, tc.localOnly)
			}
			// The question is answered: another answer changes nothing.
			again := loginState.call(context.Background(), loginInput{Sync: "all"})
			mustContain(t, "second answer", again, "No question about which projects sync is waiting")
			if len(spawnedUploads) != len(uploads)+1 {
				t.Errorf("a second answer started another upload")
			}
		})
	}
}

// A project the machine has no memory in is checked with the user, and
// the question stays open.
func TestLoginTool_SyncUnknownProject(t *testing.T) {
	signInWithMemory(t)
	got := loginState.call(context.Background(), loginInput{SyncProjects: []string{"nope"}})
	mustContain(t, "answer", got, "This machine has no memory in nope")
	got = loginState.call(context.Background(), loginInput{Sync: "none"})
	mustContain(t, "answer after", got, "kept on this machine only: old-job, work")
}

// A sync answer with no question asked changes nothing: the agent can't
// sync projects on its own.
func TestLoginTool_SyncUnasked(t *testing.T) {
	iss := oidctest.New(t)
	signInServer(t, iss)
	loginTool(t, false)
	got := loginState.call(context.Background(), loginInput{Sync: "all"})
	mustContain(t, "answer", got, "No question about which projects sync is waiting, so nothing changed")
	if len(spawnedUploads) != 0 {
		t.Errorf("an unasked upload started: %v", spawnedUploads)
	}
}

// An answer after this machine signed in elsewhere (or out) changes
// nothing: the question was about another account or server.
func TestLoginTool_SyncAfterSigningElsewhere(t *testing.T) {
	signInWithMemory(t)
	s, _ := remotes.Load()
	r, _ := s.DefaultRemote()
	if _, err := remotes.Take(r.Name); err != nil {
		t.Fatal(err)
	}
	got := loginState.call(context.Background(), loginInput{Sync: "all"})
	mustContain(t, "answer", got, "No question about which projects sync is waiting")
	if len(spawnedUploads) != 1 {
		t.Errorf("an upload started for a sign-in that no longer stands: %v", spawnedUploads)
	}
}

// A question that went unanswered (the server restarted, or the agent
// never asked) can still be answered: a bare call asks it again, and an
// answer after a restart applies.
func TestLoginTool_PendingChoiceSurvivesRestart(t *testing.T) {
	signInWithMemory(t)
	loginState.mu.Lock()
	loginState.offered = nil // a restart forgets the open question
	loginState.mu.Unlock()

	got := loginState.call(context.Background(), loginInput{})
	mustContain(t, "bare call", got, "Already signed in as dana@example.com", "Ask the user which of these projects should sync")

	loginState.mu.Lock()
	loginState.offered = nil
	loginState.mu.Unlock()
	got = loginState.call(context.Background(), loginInput{SyncProjects: []string{"work"}})
	mustContain(t, "answer after a restart", got, "✓ uploading 2 memories", "kept on this machine only: old-job (3 memories)")
	if _, pending := loginflow.PendingChoice(); pending {
		t.Error("the choice is still pending after it was made")
	}
}
