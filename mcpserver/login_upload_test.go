package mcpserver

import (
	"context"
	"reflect"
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

// A first sign-in through the tool uploads nothing on its own: it
// starts the download, lists the memory already here, and hands the
// agent the question.
func TestLoginTool_AsksBeforeUploading(t *testing.T) {
	got, spawned := signInWithMemory(t)
	mustContain(t, "sign-in", got,
		"✓ signed in as dana@example.com",
		"This machine already has 5 memories in 2 projects",
		"  - old-job: 3 memories\n  - work: 2 memories",
		"Ask the user whether to upload all of it, none of it, or only some projects",
		"upload_projects")
	if strings.Contains(got, "uploading") {
		t.Errorf("the sign-in says it's uploading before anyone answered:\n%s", got)
	}
	if len(*spawned) != 1 || !(*spawned)[0] || spawnedUploads[0].Any() {
		t.Errorf("detached syncs = %v uploading %v, want one first sync uploading nothing", *spawned, spawnedUploads)
	}
}

func TestLoginTool_UploadAnswers(t *testing.T) {
	for _, tc := range []struct {
		name  string
		in    loginInput
		want  []string
		spawn *loginflow.Upload
	}{
		{"all", loginInput{Upload: "all"}, []string{"✓ uploading 5 memories from this machine, in the background"}, &loginflow.Upload{All: true}},
		{"none", loginInput{Upload: "none"}, []string{"· kept 5 memories on this machine only"}, nil},
		{"projects", loginInput{UploadProjects: []string{"work"}},
			[]string{"✓ uploading 2 memories from this machine, in the background", "· kept 3 memories on this machine only"},
			&loginflow.Upload{Projects: []string{"work"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			signInWithMemory(t)
			got := loginState.call(context.Background(), tc.in)
			mustContain(t, "answer", got, tc.want...)
			uploads := spawnedUploads[1:]
			switch {
			case tc.spawn == nil && len(uploads) != 0:
				t.Errorf("none started an upload: %v", uploads)
			case tc.spawn != nil && (len(uploads) != 1 || !reflect.DeepEqual(uploads[0], *tc.spawn)):
				t.Errorf("uploads = %v, want %v", uploads, *tc.spawn)
			}
			// The question is answered: another answer changes nothing.
			again := loginState.call(context.Background(), loginInput{Upload: "all"})
			mustContain(t, "second answer", again, "No upload is waiting for an answer")
			if len(spawnedUploads) != len(uploads)+1 {
				t.Errorf("a second answer started another upload")
			}
		})
	}
}

// A project the machine has no memory in is checked with the user, and
// the question stays open.
func TestLoginTool_UploadUnknownProject(t *testing.T) {
	signInWithMemory(t)
	got := loginState.call(context.Background(), loginInput{UploadProjects: []string{"nope"}})
	mustContain(t, "answer", got, "No memory here is in nope")
	got = loginState.call(context.Background(), loginInput{Upload: "none"})
	mustContain(t, "answer after", got, "kept 5 memories")
}

// An upload answer with no question asked uploads nothing: the agent
// can't upload on its own.
func TestLoginTool_UploadUnasked(t *testing.T) {
	iss := oidctest.New(t)
	signInServer(t, iss)
	loginTool(t, false)
	got := loginState.call(context.Background(), loginInput{Upload: "all"})
	mustContain(t, "answer", got, "No upload is waiting for an answer, so nothing was uploaded")
	if len(spawnedUploads) != 0 {
		t.Errorf("an unasked upload started: %v", spawnedUploads)
	}
}

// An answer after this machine signed in elsewhere (or out) uploads
// nothing: the question was about another account or server.
func TestLoginTool_UploadAfterSigningElsewhere(t *testing.T) {
	signInWithMemory(t)
	s, _ := remotes.Load()
	r, _ := s.DefaultRemote()
	if _, err := remotes.Take(r.Name); err != nil {
		t.Fatal(err)
	}
	got := loginState.call(context.Background(), loginInput{Upload: "all"})
	mustContain(t, "answer", got, "No upload is waiting for an answer, so nothing was uploaded")
	if len(spawnedUploads) != 1 {
		t.Errorf("an upload started for a sign-in that no longer stands: %v", spawnedUploads)
	}
}
