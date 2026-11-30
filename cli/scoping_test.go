package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/types"
)

func mkScopingFact(content, project, owner string) types.Fact {
	return types.Fact{
		ID:         types.NewFactID(),
		Content:    content,
		Source:     types.SourceUser,
		Timestamp:  time.Now(),
		CallerUser: owner,
		OwnerUser:  owner,
		Project:    project,
	}
}

// storedFacts reads facts back from st, the way a recall returns them:
// Project is then the fact's primary membership, "" for none.
func storedFacts(t *testing.T, st *store.FactStore, fs ...types.Fact) []types.Fact {
	t.Helper()
	ids := make([]types.FactID, len(fs))
	for i, f := range fs {
		ids[i] = f.ID
	}
	out, err := st.GetMany(ids)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestScopingFlags_Validate(t *testing.T) {
	cases := []struct {
		name string
		s    scopingFlags
		env  map[string]string
		err  string // substring; empty = expect nil
	}{
		{"no flags", scopingFlags{}, nil, ""},
		{"shared+private conflict", scopingFlags{Shared: true, Private: true}, nil, "mutually exclusive"},
		{"project+here conflict", scopingFlags{Project: "foo", Here: true}, nil, "mutually exclusive"},
		{"mine without identity", scopingFlags{Mine: true}, nil, "caller identity"},
		{"mine with env identity", scopingFlags{Mine: true}, map[string]string{"SHMEM_CALLER_USER": "evan@host"}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			err := tc.s.validate()
			if tc.err == "" {
				if err != nil {
					t.Errorf("unexpected error: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.err)
			}
			if !contains(err.Error(), tc.err) {
				t.Errorf("error %q does not contain %q", err.Error(), tc.err)
			}
		})
	}
}

func TestScopingFlags_Apply(t *testing.T) {
	// Bypass the cwd-walkup auto-default so these tests exercise *only*
	// the explicit-flag filter logic. Without this, running the suite
	// from anywhere inside a shmem-initialized tree would auto-scope to
	// that project and drop every fact in the test fixture.
	t.Setenv("SHMEM_DEFAULT_SCOPE", "global")
	facts := []types.Fact{
		mkScopingFact("a-private-evan", "app-a", "evan@host"),
		mkScopingFact("a-shared-evan", "app-a", "evan@host"),
		mkScopingFact("a-shared-dave", "app-a", "dave@host"), // foreign replica
		mkScopingFact("b-private-evan", "app-b", "evan@host"),
	}
	// "Shared" is a membership property now: a-shared-evan belongs to a
	// grant-bearing project (modeled via sharedSet); dave's fact is a
	// foreign replica, shared by authorship.
	sharedSet := map[types.FactID]bool{facts[1].ID: true}

	t.Run("no flags returns all", func(t *testing.T) {
		s := scopingFlags{}
		got := s.apply(facts)
		if len(got) != 4 {
			t.Errorf("got %d, want 4", len(got))
		}
	})

	t.Run("project filter", func(t *testing.T) {
		s := scopingFlags{Project: "app-a"}
		got := s.apply(facts)
		if len(got) != 3 {
			t.Errorf("got %d facts, want 3 (all app-a)", len(got))
		}
	})

	t.Run("project filter prefers member set over primary project", func(t *testing.T) {
		// b-private-evan gained an app-a membership (multi-membership):
		// the loaded set, not the display project, decides.
		s := scopingFlags{Project: "app-a", memberSet: map[types.FactID]bool{
			facts[0].ID: true, facts[1].ID: true, facts[2].ID: true, facts[3].ID: true,
		}}
		got := s.apply(facts)
		if len(got) != 4 {
			t.Errorf("got %d facts, want 4 (member set includes b-private-evan)", len(got))
		}
	})

	t.Run("mine filter", func(t *testing.T) {
		s := scopingFlags{Mine: true, CallerUser: "evan@host"}
		got := s.apply(facts)
		if len(got) != 3 {
			t.Errorf("got %d, want 3 (all evan's)", len(got))
		}
	})

	t.Run("shared filter", func(t *testing.T) {
		s := scopingFlags{Shared: true, CallerUser: "evan@host", sharedSet: sharedSet}
		got := s.apply(facts)
		if len(got) != 2 {
			t.Errorf("got %d, want 2 (granted membership + foreign replica)", len(got))
		}
	})

	t.Run("private filter", func(t *testing.T) {
		s := scopingFlags{Private: true, CallerUser: "evan@host", sharedSet: sharedSet}
		got := s.apply(facts)
		if len(got) != 2 {
			t.Errorf("got %d, want 2 (both private)", len(got))
		}
	})

	t.Run("compose: project + mine + private", func(t *testing.T) {
		s := scopingFlags{Project: "app-a", Mine: true, Private: true, CallerUser: "evan@host", sharedSet: sharedSet}
		got := s.apply(facts)
		if len(got) != 1 {
			t.Errorf("got %d, want 1 (app-a + evan + private = a-private-evan)", len(got))
		}
		if len(got) > 0 && got[0].Content != "a-private-evan" {
			t.Errorf("wrong fact: %q", got[0].Content)
		}
	})

	t.Run("compose: shared + mine as dave", func(t *testing.T) {
		// From dave's perspective his own fact is not a foreign replica,
		// but it belongs to a granted project in evan's sharedSet-free
		// view; model dave's view with his fact in the shared set.
		s := scopingFlags{Shared: true, Mine: true, CallerUser: "dave@host",
			sharedSet: map[types.FactID]bool{facts[1].ID: true, facts[2].ID: true}}
		got := s.apply(facts)
		if len(got) != 1 {
			t.Errorf("got %d, want 1 (dave's shared)", len(got))
		}
		if len(got) > 0 && got[0].Content != "a-shared-dave" {
			t.Errorf("wrong fact: %q", got[0].Content)
		}
	})
}

func TestScopingFlags_HereResolvesFromCwd(t *testing.T) {
	// Set up a fake .shmem/project marker.
	root := t.TempDir()
	t.Setenv("SHMEM_ROOT", filepath.Join(root, ".shmem-config"))

	subdir := filepath.Join(root, "myapp")
	if err := os.MkdirAll(filepath.Join(subdir, ".shmem"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subdir, ".shmem", "project"), []byte("myapp-tag"), 0600); err != nil {
		t.Fatal(err)
	}

	// chdir into the subdir so the walk-up resolves.
	prev, _ := os.Getwd()
	defer os.Chdir(prev)
	if err := os.Chdir(subdir); err != nil {
		t.Fatal(err)
	}

	s := scopingFlags{Here: true}
	if got := s.resolvedProject(); got != "myapp-tag" {
		t.Errorf("resolvedProject = %q, want myapp-tag", got)
	}
}

func TestScopingFlags_DefaultProject(t *testing.T) {
	// Set up a fake .shmem/project marker.
	root := t.TempDir()
	t.Setenv("SHMEM_ROOT", filepath.Join(root, ".shmem-config"))

	subdir := filepath.Join(root, "myapp")
	if err := os.MkdirAll(filepath.Join(subdir, ".shmem"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subdir, ".shmem", "project"), []byte("myapp-tag"), 0600); err != nil {
		t.Fatal(err)
	}

	prev, _ := os.Getwd()
	defer os.Chdir(prev)
	if err := os.Chdir(subdir); err != nil {
		t.Fatal(err)
	}

	t.Run("no flags, cwd resolves → auto-default to cwd project", func(t *testing.T) {
		s := scopingFlags{}
		if got := s.defaultProject(); got != "myapp-tag" {
			t.Errorf("defaultProject = %q, want myapp-tag", got)
		}
		if got := s.effectiveProject(); got != "myapp-tag" {
			t.Errorf("effectiveProject = %q, want myapp-tag", got)
		}
		if !s.autoScoped() {
			t.Error("autoScoped should be true for implicit cwd default")
		}
	})

	t.Run("--global disables auto-default", func(t *testing.T) {
		s := scopingFlags{Global: true}
		if got := s.defaultProject(); got != "" {
			t.Errorf("defaultProject with --global = %q, want empty", got)
		}
		if got := s.effectiveProject(); got != "" {
			t.Errorf("effectiveProject with --global = %q, want empty", got)
		}
		if s.autoScoped() {
			t.Error("autoScoped should be false when --global is set")
		}
	})

	t.Run("--project NAME wins over auto-default", func(t *testing.T) {
		s := scopingFlags{Project: "other-tag"}
		if got := s.defaultProject(); got != "" {
			t.Errorf("defaultProject with explicit --project = %q, want empty", got)
		}
		if got := s.effectiveProject(); got != "other-tag" {
			t.Errorf("effectiveProject = %q, want other-tag", got)
		}
		if s.autoScoped() {
			t.Error("autoScoped should be false when --project is set")
		}
	})

	t.Run("--here is explicit, not auto", func(t *testing.T) {
		s := scopingFlags{Here: true}
		if got := s.effectiveProject(); got != "myapp-tag" {
			t.Errorf("effectiveProject with --here = %q, want myapp-tag", got)
		}
		// --here points at the same project as auto-default, but it's an
		// explicit choice → no auto-broaden if empty.
		if s.autoScoped() {
			t.Error("autoScoped should be false when --here is explicit")
		}
	})

	t.Run("SHMEM_DEFAULT_SCOPE=global escape hatch", func(t *testing.T) {
		t.Setenv("SHMEM_DEFAULT_SCOPE", "global")
		s := scopingFlags{}
		if got := s.defaultProject(); got != "" {
			t.Errorf("defaultProject with env = %q, want empty", got)
		}
		if s.autoScoped() {
			t.Error("autoScoped should be false with SHMEM_DEFAULT_SCOPE=global")
		}
	})
}

// A replica pulled from a shared space holds only the space's
// "owner/name" membership. The implicit cwd scope must still see it, or
// a teammate's shared facts never reach an answer asked from the project
// dir (shmem#75). Explicit scopes stay exact.
func TestScopingFlags_DefaultProjectIncludesJoinedSpaces(t *testing.T) {
	root := t.TempDir()
	t.Setenv("SHMEM_ROOT", filepath.Join(root, ".shmem-config"))
	subdir := filepath.Join(root, "myapp")
	if err := os.MkdirAll(filepath.Join(subdir, ".shmem"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subdir, ".shmem", "project"), []byte("myapp"), 0600); err != nil {
		t.Fatal(err)
	}
	prev, _ := os.Getwd()
	defer os.Chdir(prev)
	if err := os.Chdir(subdir); err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(filepath.Join(root, "facts"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	local := mkScopingFact("local", "myapp", "evan@host")
	other := mkScopingFact("other project", "otherapp", "evan@host")
	replica := mkScopingFact("from alice", "", "alice@example.com")
	for _, f := range []types.Fact{local, other, replica} {
		if err := st.Add(f); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := st.AddMembership(replica.ID, "alice@example.com/team-notes", "alice@example.com", time.Time{}); err != nil {
		t.Fatal(err)
	}
	facts := storedFacts(t, st, local, other, replica)

	contents := func(fs []types.Fact) []string {
		var out []string
		for _, f := range fs {
			out = append(out, f.Content)
		}
		return out
	}
	cases := []struct {
		name  string
		scope scopingFlags
		want  []string
	}{
		{"auto-default adds joined spaces", scopingFlags{}, []string{"local", "from alice"}},
		{"--here stays exact", scopingFlags{Here: true}, []string{"local"}},
		{"query --ids stays exact", scopingFlags{NoSpaces: true}, []string{"local"}},
		{"--project stays exact", scopingFlags{Project: "myapp"}, []string{"local"}},
		{"--project names the space", scopingFlags{Project: "alice@example.com/team-notes"}, []string{"from alice"}},
		{"--global sees everything", scopingFlags{Global: true}, []string{"local", "other project", "from alice"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := tc.scope
			s.LoadSets(st)
			got := contents(s.apply(facts))
			if strings.Join(got, "|") != strings.Join(tc.want, "|") {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}

	s := scopingFlags{}
	s.LoadSets(st)
	if got := strings.Join(s.activeFilters(), ","); got != "project=myapp,space=alice@example.com/team-notes" {
		t.Errorf("activeFilters = %q", got)
	}
}

func TestScopingFlags_DefaultProjectIncludesTeammateFacts(t *testing.T) {
	root := t.TempDir()
	t.Setenv("SHMEM_ROOT", filepath.Join(root, ".shmem-config"))
	subdir := filepath.Join(root, "myapp")
	if err := os.MkdirAll(filepath.Join(subdir, ".shmem"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subdir, ".shmem", "project"), []byte("myapp"), 0600); err != nil {
		t.Fatal(err)
	}
	prev, _ := os.Getwd()
	defer os.Chdir(prev)
	if err := os.Chdir(subdir); err != nil {
		t.Fatal(err)
	}
	if _, err := projects.CreateProject("secret", ""); err != nil {
		t.Fatal(err)
	}
	if err := projects.SetProjectPrivate("secret", true); err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(filepath.Join(root, "facts"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	var facts []types.Fact
	// place adds f, pulled here as a replica when owner isn't alice's
	// local stamp, with one membership placed by actor.
	place := func(f types.Fact, project, actor string, meta map[string]string) types.Fact {
		f.Metadata = meta
		if err := st.Add(f); err != nil {
			t.Fatal(err)
		}
		if project != "" {
			if _, err := st.AddMembership(f.ID, project, actor, time.Time{}); err != nil {
				t.Fatal(err)
			}
		}
		facts = append(facts, f)
		return f
	}
	pulled := map[string]string{store.ViaKey: store.ViaPull}
	place(mkScopingFact("local", "myapp", "alice@laptop"), "", "", nil)
	// bob wrote into alice's shared project team-notes; alice pulled it
	place(mkScopingFact("from bob", "", "bob@example.com"), "team-notes", "bob@example.com", pulled)
	place(mkScopingFact("[share-event] share 1 fact(s)", "", "bob@example.com"), "team-notes", "bob@example.com",
		map[string]string{store.ViaKey: store.ViaPull, "kind": "share-event"})
	// alice's own fact in team-notes is in the project it was captured in too
	place(mkScopingFact("filed in team-notes", "team-notes", "alice@laptop"), "", "", nil)
	// bob's write into a project alice keeps private
	place(mkScopingFact("from bob, private", "", "bob@example.com"), "secret", "bob@example.com", pulled)
	// a replica of bob's that alice filed into her own project herself
	place(mkScopingFact("refiled by alice", "", "bob@example.com"), "research", "alice@example.com", pulled)
	place(mkScopingFact("research notes", "research", "alice@laptop"), "", "", nil)
	// alice's own fact, pulled from her other machine
	place(mkScopingFact("from my desktop", "", "alice@example.com"), "notes", "alice@example.com", pulled)

	facts = storedFacts(t, st, facts...)
	contents := func(fs []types.Fact) string {
		var out []string
		for _, f := range fs {
			out = append(out, f.Content)
		}
		return strings.Join(out, "|")
	}
	me := scopingFlags{CallerUser: "alice@laptop", Account: "alice@example.com"}
	cases := []struct {
		name  string
		scope scopingFlags
		want  string
	}{
		{"auto-default adds teammates' facts in own projects", me, "local|from bob"},
		{"--here stays exact", scopingFlags{Here: true, CallerUser: me.CallerUser, Account: me.Account}, "local"},
		{"--project names the team project", scopingFlags{Project: "team-notes", CallerUser: me.CallerUser, Account: me.Account},
			"from bob|[share-event] share 1 fact(s)|filed in team-notes"},
		{"unknown account adds nothing", scopingFlags{CallerUser: me.CallerUser}, "local"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := tc.scope
			s.LoadSets(st)
			if got := contents(s.apply(facts)); got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}

	s := me
	s.LoadSets(st)
	if got := strings.Join(s.activeFilters(), ","); got != "project=myapp,space=team-notes" {
		t.Errorf("activeFilters = %q", got)
	}
}

func TestScopingFlags_DefaultProject_NoMarker(t *testing.T) {
	// In a directory with no .shmem/project marker walking up.
	root := t.TempDir()
	t.Setenv("SHMEM_ROOT", filepath.Join(root, ".shmem-config"))
	prev, _ := os.Getwd()
	defer os.Chdir(prev)
	if err := os.Chdir(root); err != nil {
		t.Fatal(err)
	}

	s := scopingFlags{}
	if got := s.defaultProject(); got != "" {
		t.Errorf("defaultProject with no marker = %q, want empty (no narrower context)", got)
	}
	if s.autoScoped() {
		t.Error("autoScoped should be false when no marker resolves")
	}
}

func TestScopingFlags_Validate_GlobalConflicts(t *testing.T) {
	cases := []struct {
		name string
		s    scopingFlags
		err  string
	}{
		{"global+project conflict", scopingFlags{Global: true, Project: "foo"}, "mutually exclusive"},
		{"global+here conflict", scopingFlags{Global: true, Here: true}, "mutually exclusive"},
		{"global alone is fine", scopingFlags{Global: true}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.s.validate()
			if tc.err == "" {
				if err != nil {
					t.Errorf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !contains(err.Error(), tc.err) {
				t.Errorf("expected error containing %q, got %v", tc.err, err)
			}
		})
	}
}

// Memory with no project, such as what the Claude app connector saves
// and a pull brings down, belongs to the account: every project scope
// includes it. Another person's replica and share-event records never
// come in that way, and query --ids keeps to the project alone.
func TestScopingFlags_AccountWideMemory(t *testing.T) {
	root := t.TempDir()
	t.Setenv("SHMEM_ROOT", filepath.Join(root, ".shmem-config"))
	subdir := filepath.Join(root, "myapp")
	if err := os.MkdirAll(filepath.Join(subdir, ".shmem"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subdir, ".shmem", "project"), []byte("myapp"), 0600); err != nil {
		t.Fatal(err)
	}
	prev, _ := os.Getwd()
	defer os.Chdir(prev)
	if err := os.Chdir(subdir); err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(filepath.Join(root, "facts"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	pulled := map[string]string{store.ViaKey: store.ViaPull}
	var placed []types.Fact
	place := func(f types.Fact, meta map[string]string, membership string) {
		f.Metadata = meta
		if err := st.Add(f); err != nil {
			t.Fatal(err)
		}
		if membership != "" {
			if _, err := st.AddMembership(f.ID, membership, f.OwnerUser, time.Time{}); err != nil {
				t.Fatal(err)
			}
		}
		placed = append(placed, f)
	}
	place(mkScopingFact("in myapp", "myapp", "alice@laptop"), nil, "")
	place(mkScopingFact("note to self", "", "alice@laptop"), nil, "")
	place(mkScopingFact("from the Claude app", "", "alice@example.com"), pulled, "")
	place(mkScopingFact("bob's replica", "", "bob@example.com"), pulled, "")
	place(mkScopingFact("[share-event] unshare", "", "alice@example.com"),
		map[string]string{store.ViaKey: store.ViaPull, "kind": "share-event"}, "")
	place(mkScopingFact("in otherapp", "otherapp", "alice@laptop"), nil, "")
	place(mkScopingFact("in a space", "", "carol@example.com"), map[string]string{store.ViaKey: store.ViaSweep}, "carol@example.com/team")
	facts := storedFacts(t, st, placed...)

	me := scopingFlags{CallerUser: "alice@laptop", Account: "alice@example.com"}
	with := func(f func(*scopingFlags)) scopingFlags {
		s := me
		f(&s)
		return s
	}
	cases := []struct {
		name  string
		scope scopingFlags
		want  string
	}{
		{"auto-default", me, "in myapp|note to self|from the Claude app|in a space"},
		{"--here", with(func(s *scopingFlags) { s.Here = true }), "in myapp|note to self|from the Claude app"},
		{"--project another", with(func(s *scopingFlags) { s.Project = "otherapp" }), "note to self|from the Claude app|in otherapp"},
		{"--project default", with(func(s *scopingFlags) { s.Project = "default" }),
			"note to self|from the Claude app|bob's replica|[share-event] unshare"},
		{"--project names a space", with(func(s *scopingFlags) { s.Project = "carol@example.com/team" }),
			"note to self|from the Claude app|in a space"},
		{"query --ids", with(func(s *scopingFlags) { s.NoSpaces = true }), "in myapp"},
		{"--mine", with(func(s *scopingFlags) { s.Mine = true; s.Here = true }), "in myapp|note to self|from the Claude app"},
		{"account unknown", scopingFlags{CallerUser: "alice@laptop", Here: true}, "in myapp|note to self"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := tc.scope
			s.LoadSets(st)
			var got []string
			for _, f := range s.apply(facts) {
				got = append(got, f.Content)
			}
			if strings.Join(got, "|") != tc.want {
				t.Errorf("got %q, want %q", strings.Join(got, "|"), tc.want)
			}
		})
	}
}

// An auto-scoped read broadens when nothing kept is from the project or
// its joined spaces, even if account-wide memory matched.
func TestScopingFlags_ShouldBroaden(t *testing.T) {
	root := t.TempDir()
	t.Setenv("SHMEM_ROOT", filepath.Join(root, ".shmem-config"))
	subdir := filepath.Join(root, "myapp")
	if err := os.MkdirAll(filepath.Join(subdir, ".shmem"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subdir, ".shmem", "project"), []byte("myapp"), 0600); err != nil {
		t.Fatal(err)
	}
	prev, _ := os.Getwd()
	defer os.Chdir(prev)
	if err := os.Chdir(subdir); err != nil {
		t.Fatal(err)
	}

	inApp := mkScopingFact("in myapp", "myapp", "alice@laptop")
	acct := mkScopingFact("note to self", "", "alice@laptop")
	auto := scopingFlags{CallerUser: "alice@laptop"}
	here := scopingFlags{CallerUser: "alice@laptop", Here: true}
	cases := []struct {
		name  string
		scope scopingFlags
		facts []types.Fact
		want  bool
	}{
		{"nothing kept", auto, nil, true},
		{"only account-wide", auto, []types.Fact{acct}, true},
		{"a project fact", auto, []types.Fact{acct, inApp}, false},
		{"explicit scope never broadens", here, []types.Fact{acct}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := tc.scope
			if got := s.shouldBroaden(tc.facts); got != tc.want {
				t.Errorf("shouldBroaden = %v, want %v", got, tc.want)
			}
		})
	}
}

// Signed out, the account this machine last synced as still owns its
// memories: login re-owned them to it, and logout leaves the sync
// state behind. A teammate's pre-marker replica still stays out.
func TestScopingFlags_SignedOutKeepsTheLastAccount(t *testing.T) {
	root := t.TempDir()
	t.Setenv("SHMEM_ROOT", root)
	t.Setenv("SHMEM_CALLER_USER", "alice@laptop")
	if err := os.MkdirAll(filepath.Join(root, ".sync"), 0700); err != nil {
		t.Fatal(err)
	}
	state := `{"remote_url": "https://shmem.example/mcp", "account": "alice@example.com"}`
	if err := os.WriteFile(filepath.Join(root, ".sync", "state.json"), []byte(state), 0600); err != nil {
		t.Fatal(err)
	}
	s := scopingFlags{Project: "myapp"}
	if err := s.validate(); err != nil {
		t.Fatal(err)
	}
	if s.Account != "alice@example.com" {
		t.Fatalf("account = %q, want the last synced one", s.Account)
	}
	mine := mkScopingFact("note to self", "", "alice@example.com")
	theirs := mkScopingFact("bob's old replica", "", "bob@example.com")
	if !s.inProject(mine, "myapp") || s.inProject(theirs, "myapp") {
		t.Errorf("signed out: own memory in = %v (want true), teammate's in = %v (want false)",
			s.inProject(mine, "myapp"), s.inProject(theirs, "myapp"))
	}
	// Memory saved on the account's other machine and pulled here
	// before the logout is still the reader's own.
	other := mkScopingFact("saved on the desktop", "", "alice@example.com")
	other.CallerUser = "alice@desktop"
	other.Metadata = map[string]string{store.ViaKey: store.ViaPull}
	if !s.inProject(other, "myapp") {
		t.Error("signed out: memory pulled from the account's other machine dropped out")
	}
}
