package types

import (
	"errors"
	"maps"
	"strings"
	"testing"
)

// Free keys and free values of kind pass unchanged, whoever wrote them: a
// skill's kind and shmem_version, a capture integration's client. The
// read label's earlier key, shmem_kind, is the caller's for every value
// but read, and the earlier read keys (shmem_read_tool, ...) are free.
func TestCheckClientMetaKeepsFreeKeys(t *testing.T) {
	for _, in := range []map[string]string{
		nil, {},
		{"kind": "feedback", "shmem_version": "0.3.52", "topic": "sync"},
		{"kind": "bug-report", "client": "cowork", "shmem": "x", "my_shmem_key": "y"},
		{"title": "t", "shared.branch": "dev", "stamp": "not a stamp", "kindness": "read"},
		{"shmem_kind": "note", "shmem_read_tool": "ask_memory"},
	} {
		got, err := CheckClientMeta(in)
		if err != nil {
			t.Errorf("%v: %v", in, err)
		}
		if !maps.Equal(got, in) {
			t.Errorf("%v came back as %v", in, got)
		}
	}
}

// Stamped keys are dropped without an error; the rest is kept, the
// provenance stamps included, and the caller's map is left alone.
func TestCheckClientMetaDropsStampedKeys(t *testing.T) {
	in := map[string]string{
		"caller_user": "mallory", "caller_agent": "x", "via": "wire", "replica": "1",
		"author_stamp": "a@b", "stamp_repo": "github.com/acme/x", "stamp_host": "h",
		"dedup_key": "k", "import_key": "i", "snapshot_id": "s", "branch": "dev",
	}
	before := maps.Clone(in)
	got, err := CheckClientMeta(in)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"branch": "dev", "stamp_repo": "github.com/acme/x", "stamp_host": "h"}
	if !maps.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
	if !maps.Equal(in, before) {
		t.Errorf("the caller's map was changed: %v", in)
	}
}

// A reserved key, or a reserved value of kind, refuses the metadata with
// an error naming each one.
func TestCheckClientMetaRefusesReserved(t *testing.T) {
	for _, c := range []struct {
		meta map[string]string
		want []string
	}{
		{map[string]string{"capture": "add_memory"}, []string{`key "capture"`}},
		{map[string]string{"session_id": "s", "branch": "dev"}, []string{`key "session_id"`}},
		{map[string]string{"distilled_from": "a,b", "edited_from": "c"}, []string{`key "distilled_from"`, `key "edited_from"`}},
		{map[string]string{"kind": "read", "read_tool": "ask_memory"}, []string{`kind="read"`, `key "read_tool"`}},
		{map[string]string{"read_query": "q", "read_returned": "a,b"}, []string{`key "read_query"`, `key "read_returned"`}},
		{map[string]string{"kind": "read"}, []string{`kind="read"`}},
		{map[string]string{"kind": "share-event", "event": "share"}, []string{`kind="share-event"`}},
		// The store takes the label's earlier spelling as the label, so
		// it is refused too, for as long as the store does.
		{map[string]string{"shmem_kind": "read"}, []string{`shmem_kind="read"`}},
		{map[string]string{"parent_fact_id": "x", "caller_user": "m"}, []string{`key "parent_fact_id"`}},
	} {
		got, err := CheckClientMeta(c.meta)
		if !errors.Is(err, ErrReservedMetaKey) || got != nil {
			t.Errorf("%v: got %v, %v; want ErrReservedMetaKey", c.meta, got, err)
			continue
		}
		for _, w := range c.want {
			if !strings.Contains(err.Error(), w) {
				t.Errorf("%v: error %q does not name %s", c.meta, err, w)
			}
		}
	}
}

// Every class in the registry behaves as its entry says, so an entry
// added later is enforced without a change elsewhere.
func TestMetaRegistryClasses(t *testing.T) {
	for _, e := range MetaRegistry() {
		k := e.Key
		if e.Prefix {
			k += "x"
		}
		got, ok := LookupMetaKey(k)
		if !ok || got.Key != e.Key {
			t.Errorf("%s: lookup = %+v, %v", k, got, ok)
		}
		meta := map[string]string{k: "v", "free": "1"}
		out, err := CheckClientMeta(meta)
		switch e.Class {
		case MetaFree:
			if err != nil || out[k] != "v" {
				t.Errorf("free %s: %v, %v", k, out, err)
			}
		case MetaStamped:
			if err != nil || out[k] != "" || out["free"] != "1" {
				t.Errorf("stamped %s: %v, %v", k, out, err)
			}
		case MetaReservedKey:
			if !errors.Is(err, ErrReservedMetaKey) {
				t.Errorf("reserved %s: %v, %v", k, out, err)
			}
		case MetaReservedValue:
			if err != nil || out[k] != "v" {
				t.Errorf("reserved-value %s with a free value: %v, %v", k, out, err)
			}
			for _, rv := range e.Values {
				if _, err := CheckClientMeta(map[string]string{k: rv.Value}); !errors.Is(err, ErrReservedMetaKey) {
					t.Errorf("%s=%s: %v, want ErrReservedMetaKey", k, rv.Value, err)
				}
			}
		}
	}
}

// kind travels to other accounts with any value but read; a read's label
// never leaves its owner's account.
func TestMetaTravel(t *testing.T) {
	for _, c := range []struct {
		k, v string
		want MetaTravel
	}{
		{"kind", "feedback", TravelAudience},
		{"kind", "share-event", TravelAudience},
		{"kind", "read", TravelHome},
		{"title", "t", TravelAudience},
		{"narrated", "true", TravelAudience},
		{"shared.branch", "dev", TravelAudience},
		{"shared.", "x", TravelHome},
		{"author_stamp", "a@b", TravelWire},
		{"replica", "1", TravelWire},
		{"session_id", "s", TravelHome},
		{"stamp_repo", "r", TravelHome},
		{"read_tool", "ask_memory", TravelHome},
		{"client", "cowork", TravelHome},
	} {
		if got := MetaTravelOf(c.k, c.v); got != c.want {
			t.Errorf("%s=%s travels %d, want %d", c.k, c.v, got, c.want)
		}
	}
}

// ServerOnly keys are dropped even from replication; the other stamped
// keys ride along with a replicated fact.
func TestServerOnlyMetaKey(t *testing.T) {
	for k, want := range map[string]bool{
		"caller_user": true, "caller_agent": true, "via": true,
		"replica": false, "author_stamp": false, "stamp_repo": false, "dedup_key": false, "kind": false,
	} {
		if got := ServerOnlyMetaKey(k); got != want {
			t.Errorf("ServerOnlyMetaKey(%q) = %v, want %v", k, got, want)
		}
	}
}

// The registry names the keys other files of this package define.
func TestMetaRegistryNamesTypesKeys(t *testing.T) {
	for k, class := range map[string]MetaClass{
		AuthorStampKey: MetaStamped, StampRepo: MetaFree, StampAppProject: MetaFree,
		MetaNarrated: MetaReservedKey, MetaSubagentID: MetaReservedKey, MetaTranscriptPath: MetaReservedKey,
		MetaMessageID: MetaReservedKey, MetaParentMessageID: MetaReservedKey, MetaToolUseID: MetaReservedKey,
		MetaParentToolUseID: MetaReservedKey, MetaPromptHash: MetaReservedKey, MetaReplyHash: MetaReservedKey,
		MetaParentFactID: MetaReservedKey, MetaKind: MetaReservedValue, MetaSnapshotID: MetaStamped,
	} {
		if e, _ := LookupMetaKey(k); e.Class != class {
			t.Errorf("%s: class %d, want %d", k, e.Class, class)
		}
	}
}

// Every provenance stamp is a free key that stays with its owner: a
// caller's write and a snapshot keep it (not stamped, not reserved), and
// it never travels to another account. qa keeps teammates' stamps from
// the synthesis model by IsStampKey and the wire and audience paths by
// the registry's travel class, so the two must agree on every stamp.
func TestStampsAreFreeAndStayHome(t *testing.T) {
	all := []string{StampRepo, StampBranch, StampDir, StampHost, StampCloud, StampProjectSource, StampAppProject,
		StampPrefix + "future_key"}
	meta := map[string]string{}
	for _, k := range all {
		meta[k] = "v"
	}
	kept, err := CheckClientMeta(meta)
	if err != nil {
		t.Fatalf("CheckClientMeta refused stamps: %v", err)
	}
	for _, k := range all {
		e, _ := LookupMetaKey(k)
		switch {
		case !IsStampKey(k):
			t.Errorf("%s: not a stamp key", k)
		case e.Class != MetaFree || StampedMetaKey(k) || ReservedMetaValue(k, "v"):
			t.Errorf("%s: class %d, want free", k, e.Class)
		case MetaTravelOf(k, "v") != TravelHome:
			t.Errorf("%s: travels to other accounts; stamps stay with their owner", k)
		case kept[k] != "v":
			t.Errorf("%s: dropped from a caller's write", k)
		}
	}
}
