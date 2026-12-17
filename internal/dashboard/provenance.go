package dashboard

import (
	"net/http"
	"strings"

	"github.com/second-moment-ai/shmem/internal/qa"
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

// Why a source can't be shown. A source is one of the sharer's own facts,
// so it reaches this machine through the normal pull, and a delete
// reaches it the same way; nothing here fetches facts from the server.
const (
	sourceDeleted    = "deleted"    // deleted since the share was made, per the sharer's server root
	sourceAbsent     = "absent"     // not in this machine's store (yet): it arrives with sync
	sourceUnrecorded = "unrecorded" // a redacted copy whose source this account's ledger doesn't name
	sourceUnasked    = "unasked"    // the server couldn't say how this share was made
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
	// "redacted", "edited", or "" when its facts were shared as written.
	Derived string        `json:"derived,omitempty"`
	Sources []shareSource `json:"sources"`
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
//	                             share it is; the server (share_show) says
//	                             how each was made and which sources were
//	                             deleted since
//	?sources=<ids>               facts already known to be the sources (a
//	                             nomination's span, a distilled fact's
//	                             distilled_from)
func (s *Server) handleShareSources(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	var out shareSources
	var ids []string
	deleted := map[string]bool{}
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
				// Without the server's answer, how the share was made is
				// unknown: say so rather than call it shared as written.
				out.Sources = append(out.Sources, shareSource{Citation: qa.Citation{FactID: id}, Missing: sourceUnasked})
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
				for _, id := range shown.Derived.Deleted {
					deleted[id] = true
				}
			}
		}
	case q.Get("sources") != "":
		// of names the fact these are the sources of (a distilled fact's
		// page): a teammate's fact lists no sources, only who shared it.
		if of := q.Get("of"); of != "" {
			if by := s.receivedFrom([]string{of}); by != "" {
				writeJSON(w, shareSources{SharedBy: personName(by), Sources: []shareSource{}})
				return
			}
		}
		ids = splitIDs(q.Get("sources"))
	default:
		writeError(w, http.StatusBadRequest, "shared or sources is required")
		return
	}

	resolved, err := s.resolveSources(dedupe(ids), deleted)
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

// receivedFrom names who shared ids when this machine holds one of them as
// someone else's fact, and returns "" otherwise. Arrived bytes carry the
// store.ViaKey marker, which a fact can't spoof.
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
		// A replica of someone else's space, or a teammate's fact pulled
		// into this account's root (shared or written into one of its
		// projects); an own fact pulled from another machine is the
		// user's.
		switch f.Metadata[store.ViaKey] {
		case store.ViaWire, store.ViaSweep, store.ViaPull:
			if p := f.Person(); !isOwnPerson(p) {
				return p
			}
		}
	}
	return ""
}

// resolveSources describes the sources by id, in order, from the local
// store. One not here is deleted when the server said so, and otherwise
// hasn't arrived yet.
func (s *Server) resolveSources(ids []string, deleted map[string]bool) ([]shareSource, error) {
	memDB, closeMemDB, err := s.openMemDB()
	if err != nil {
		return nil, err
	}
	defer closeMemDB()
	out := make([]shareSource, 0, len(ids))
	for _, id := range ids {
		f, err := memDB.Store.Get(types.FactID(id))
		switch {
		case err == nil && f != nil:
			out = append(out, shareSource{Citation: qa.DescribeFact(*f, 0)})
		case deleted[id]:
			out = append(out, shareSource{Citation: qa.Citation{FactID: id}, Missing: sourceDeleted})
		default:
			out = append(out, shareSource{Citation: qa.Citation{FactID: id}, Missing: sourceAbsent})
		}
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
