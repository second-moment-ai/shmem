package shareclient

import (
	"fmt"
	"sync"
	"testing"
)

// The fetch, the hooks and a local shmem-mcp change the inbox at once;
// none may save over another's change.
func TestInboxChangesDontLoseEachOther(t *testing.T) {
	t.Setenv("SHMEM_ROOT", t.TempDir())
	var wg sync.WaitGroup
	took := make(chan int, 100)
	for i := range 50 {
		wg.Add(2)
		go func() { defer wg.Done(); AddNotice(fmt.Sprint(i)) }()
		go func() { defer wg.Done(); took <- len(TakeInbox().Notices) }()
	}
	wg.Wait()
	close(took)
	n := len(TakeInbox().Notices)
	for k := range took {
		n += k
	}
	if n != 50 {
		t.Errorf("delivered %d notices; want each of 50 exactly once", n)
	}
}
