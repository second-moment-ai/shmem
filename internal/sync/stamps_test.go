package sync

import (
	"context"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/types"
)

// syncStamps is a full set of provenance stamps, every stamp_* key.
var syncStamps = map[string]string{
	types.StampRepo: "github.com/acme/billing", types.StampBranch: "main", types.StampDir: "~/src/billing",
	types.StampHost: "laptop", types.StampCloud: "codespaces", types.StampProjectSource: "marker",
	types.StampAppProject: "Q3 planning",
}

func withSyncStamps(extra map[string]string) map[string]string {
	m := map[string]string{}
	for k, v := range syncStamps {
		m[k] = v
	}
	for k, v := range extra {
		m[k] = v
	}
	return m
}

func checkSyncStamps(t *testing.T, where string, got map[string]string) {
	t.Helper()
	for k, v := range syncStamps {
		if got[k] != v {
			t.Errorf("%s: %s = %q, want %q (%v)", where, k, got[k], v, got)
		}
	}
}

// A fact's provenance stamps make the whole trip between the owner's
// machines: pushed straight to the server, or queued while offline and
// drained later, they reach the server as written; and a fact pulled from
// the owner's other machine is stored here with them.
func TestSyncCarriesStampsBothWays(t *testing.T) {
	for _, offline := range []bool{false, true} {
		name := map[bool]string{false: "online push", true: "queued then drained"}[offline]
		stub, ts := newStub(t)
		stub.failNext.Store(offline)
		s, _, local := newOrchestrator(t, ts.URL)
		id, err := s.Insert(name, types.SourceUser, time.Now(), withSyncStamps(map[string]string{"caller_user": "tester"}))
		if err != nil {
			t.Fatalf("%s: Insert: %v", name, err)
		}
		if f, err := local.Store.Get(id); err != nil || f == nil {
			t.Fatalf("%s: local copy: %v", name, err)
		} else {
			checkSyncStamps(t, name+" local copy", f.Metadata)
		}
		if offline {
			stub.failNext.Store(false)
			if res, err := s.FlushPending(context.Background()); err != nil || res.Sent != 1 {
				t.Fatalf("%s: FlushPending: %v %+v", name, err, res)
			}
		}
		got := stub.lastAdd.Load()
		if got == nil {
			t.Fatalf("%s: the server received nothing", name)
		}
		checkSyncStamps(t, name+" on the wire", got.Metadata)
	}

	stub, ts := newStub(t)
	stub.pullFacts = []types.Fact{{
		ID: "remote-stamped", Content: "captured on the owner's other machine", Source: types.SourceUser,
		Timestamp: time.Now().Add(-time.Hour), DedupKey: "remote-stamped-key",
		Metadata: withSyncStamps(map[string]string{"kind": "note"}),
	}}
	s, _, local := newOrchestrator(t, ts.URL)
	if err := s.PullThenRead(context.Background()); err != nil {
		t.Fatalf("PullThenRead: %v", err)
	}
	f, err := local.Store.Get("remote-stamped")
	if err != nil || f == nil {
		t.Fatalf("pulled fact not stored: %v", err)
	}
	checkSyncStamps(t, "pulled", f.Metadata)
	if f.Metadata[store.ViaKey] != store.ViaPull || f.Metadata["kind"] != "note" {
		t.Errorf("pulled metadata = %v, want it as received plus via=pull", f.Metadata)
	}
}
