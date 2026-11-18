package dashboard

import (
	"context"
	"net/http"
	"strings"

	"github.com/second-moment-ai/shmem/internal/qa"
	"github.com/second-moment-ai/shmem/internal/remotedb"
	"github.com/second-moment-ai/shmem/internal/shareclient"
	"github.com/second-moment-ai/shmem/internal/sharing"
	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/sync"
	"github.com/second-moment-ai/shmem/internal/types"
)

// A share's provenance, for its sharer: the facts it was made from,
// described like an answer's Sources and opened in the same panel. Only
// the sharer's own shares have sources. A teammate's share names who
// shared it, and nothing more: its sources are facts only the teammate
// can open.

// Why a source can't be shown.
const (
	sourceDeleted    = "deleted"    // no longer in the store or on the server
	sourceUnrecorded = "unrecorded" // a redacted copy whose source this account's ledger doesn't name
	sourceUnreached  = "unreached"  // not on this machine, and the server couldn't be asked
)

// shareSource is one source of a share.
type shareSource struct {
	qa.Citation
	// Missing says why the source can't be shown ("" when it can).
	Missing string `json:"missing,omitempty"`
}

// shareSources is /api/shares/sources' response.
type shareSources struct {
	// SharedBy names the teammate whose share this is; such a share
	// lists no sources.
	SharedBy string `json:"shared_by,omitempty"`
	// Derived is how the share was made from its sources: "distilled",
	// "redacted", or "" when its facts were shared as written.
	Derived string        `json:"derived,omitempty"`
	Sources []shareSource `json:"sources"`
}

// fetchOwnFacts fetches facts by id from the account's own root on its
// server, for sources this machine doesn't hold. Tests replace it.
var fetchOwnFacts = func(ctx context.Context, ids []types.FactID) ([]types.Fact, error) {
	rem, ok := shareclient.Remote()
	if !ok {
		return nil, nil
	}
	r, err := remotedb.New(ctx, remotedb.Config{URL: rem.URL, Token: rem.Token})
	if err != nil {
		return nil, err
	}
	defer r.Close()
	return r.GetFacts(ctx, ids, "")
}

// isOwnPerson reports whether person — a share log entry's owner — is
// the dashboard's user.
func isOwnPerson(person string) bool {
	if person == "" {
		return true
	}
	for _, id := range dashboardAsker() {
		if id != "" && id == person {
			return true
		}
	}
	return false
}

// personName is how a teammate is shown: their display name when known.
func personName(person string) string {
	if n := sync.CachedPeople("")[person]; n != "" {
		return n
	}
	return person
}

// handleShareSources serves GET /api/shares/sources.
//
//	?shared=<ids>[&by=<person>]  the facts a share placed (a span, or one
//	                             distilled or redacted fact), and whose
//	                             share it is; each placed fact's sources
//	                             come from the server (share_show)
//	?sources=<ids>               facts already known to be the sources (a
//	                             nomination's span, a distilled fact's
//	                             distilled_from)
func (s *Server) handleShareSources(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	var out shareSources
	var ids []string
	switch {
	case q.Get("shared") != "":
		if _, ok := shareclient.Remote(); !ok {
			writeError(w, http.StatusForbidden, "a share's sources come from your shmem server, and none is configured")
			return
		}
		if by := q.Get("by"); !isOwnPerson(by) {
			writeJSON(w, shareSources{SharedBy: personName(by), Sources: []shareSource{}})
			return
		}
		placed := splitIDs(q.Get("shared"))
		if by := s.receivedFrom(placed); by != "" {
			writeJSON(w, shareSources{SharedBy: personName(by), Sources: []shareSource{}})
			return
		}
		for _, id := range placed {
			var shown struct {
				SharedBy string             `json:"shared_by"`
				Derived  sharing.Derivation `json:"derived"`
			}
			if err := shareCall(r, "share_show", map[string]any{"fact_id": id, "limit": 1}, &shown); err != nil {
				// Not in the account's root (or the server can't say):
				// the placed fact is all there is to show.
				ids = append(ids, id)
				continue
			}
			if shown.SharedBy != "" {
				writeJSON(w, shareSources{SharedBy: shown.SharedBy, Sources: []shareSource{}})
				return
			}
			switch {
			case shown.Derived.Kind == "":
				ids = append(ids, id)
			case len(shown.Derived.SourceIDs) == 0:
				out.Derived = shown.Derived.Kind
				out.Sources = append(out.Sources, shareSource{Missing: sourceUnrecorded})
			default:
				out.Derived = shown.Derived.Kind
				ids = append(ids, shown.Derived.SourceIDs...)
			}
		}
	case q.Get("sources") != "":
		ids = splitIDs(q.Get("sources"))
	default:
		writeError(w, http.StatusBadRequest, "shared or sources is required")
		return
	}

	resolved, err := s.resolveSources(r.Context(), dedupe(ids))
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	out.Sources = append(resolved, out.Sources...)
	base := "http://" + r.Host
	for i := range out.Sources {
		out.Sources[i].N = i + 1
		if out.Sources[i].Missing == "" {
			out.Sources[i].URL = FactURL(base, out.Sources[i].FactID)
		}
	}
	if out.Sources == nil {
		out.Sources = []shareSource{}
	}
	writeJSON(w, out)
}

// receivedFrom names who shared ids when this machine holds them as a
// replica of someone else's space, and returns "" otherwise. A replica is
// marked by the store.ViaKey marker, which a fact can't spoof.
func (s *Server) receivedFrom(ids []string) string {
	memDB, closeMemDB, err := s.openMemDB()
	if err != nil {
		return ""
	}
	defer closeMemDB()
	for _, id := range ids {
		f, err := memDB.Store.Get(types.FactID(id))
		if err != nil || f == nil {
			continue
		}
		switch f.Metadata[store.ViaKey] {
		case store.ViaWire, store.ViaSweep:
			if p := f.Person(); !isOwnPerson(p) {
				return p
			}
		}
	}
	return ""
}

// resolveSources describes the sources by id, in order: from the local
// store, else from the account's own root on its server (a source
// captured on another machine, or before this one's sync window), else
// as deleted — or unreached, when the server couldn't be asked.
func (s *Server) resolveSources(ctx context.Context, ids []string) ([]shareSource, error) {
	memDB, closeMemDB, err := s.openMemDB()
	if err != nil {
		return nil, err
	}
	defer closeMemDB()
	found := make(map[string]types.Fact, len(ids))
	var missing []types.FactID
	for _, id := range ids {
		f, err := memDB.Store.Get(types.FactID(id))
		if err == nil && f != nil {
			found[id] = *f
		} else {
			missing = append(missing, types.FactID(id))
		}
	}
	gone := sourceDeleted
	if len(missing) > 0 {
		ctx, cancel := context.WithTimeout(ctx, shareCallBudget)
		defer cancel()
		facts, err := fetchOwnFacts(ctx, missing)
		if err != nil {
			gone = sourceUnreached
		}
		for _, f := range facts {
			found[string(f.ID)] = f
		}
	}
	out := make([]shareSource, 0, len(ids))
	for _, id := range ids {
		f, ok := found[id]
		if !ok {
			out = append(out, shareSource{Citation: qa.Citation{FactID: id}, Missing: gone})
			continue
		}
		out = append(out, shareSource{Citation: qa.DescribeFact(f, 0)})
	}
	return out, nil
}

func splitIDs(list string) []string {
	var out []string
	for _, id := range strings.Split(list, ",") {
		if id = strings.TrimSpace(id); id != "" {
			out = append(out, id)
		}
	}
	return out
}

func dedupe(ids []string) []string {
	seen := make(map[string]bool, len(ids))
	out := ids[:0:0]
	for _, id := range ids {
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}
