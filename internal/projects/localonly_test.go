package projects

import (
	"fmt"
	"sync"
	"testing"
)

// Any tag the store can hold for one's own memory can be local-only; a
// path or another account's space can't.
func TestSetLocalOnly_Tags(t *testing.T) {
	t.Setenv("SHMEM_ROOT", t.TempDir())
	for _, ok := range []string{"work", "My_Repo", "with.dot", "default", ""} {
		if err := SetLocalOnly(ok, true); err != nil {
			t.Errorf("SetLocalOnly(%q) = %v", ok, err)
		}
	}
	if !IsLocalOnly("My_Repo") || !IsLocalOnly("") || !IsLocalOnly("default") {
		t.Errorf("local-only = %v", LocalOnlyProjects())
	}
	for _, bad := range []string{"alice/team", "..", ".", "a\\b"} {
		if err := SetLocalOnly(bad, true); err == nil {
			t.Errorf("SetLocalOnly(%q) was accepted", bad)
		}
	}
}

// Concurrent changes don't lose one another.
func TestSetLocalOnly_Concurrent(t *testing.T) {
	t.Setenv("SHMEM_ROOT", t.TempDir())
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if err := SetLocalOnly(fmt.Sprintf("p%d", i), true); err != nil {
				t.Error(err)
			}
		}(i)
	}
	wg.Wait()
	if n := len(LocalOnlyProjects()); n != 20 {
		t.Errorf("%d of 20 marks survived: %v", n, LocalOnlyProjects())
	}
}
