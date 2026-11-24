package qa

import (
	"strings"

	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/types"
)

// ownership tells the asker's own facts from everyone else's. It decides
// two things: whose name a citation carries, and whose capture provenance
// (stamp_* metadata) a synthesis model may see — the asker's own only.
type ownership struct {
	isAsker map[string]bool
	// trustOwner says a fact's OwnerUser is authoritative: on a server,
	// where it is set from the writer's credentials. A local store copies
	// it from the author stamp, which changes with the machine.
	trustOwner bool
}

func newOwnership(asker []string, trustOwner bool) ownership {
	set := make(map[string]bool, len(asker))
	for _, a := range asker {
		if a != "" {
			set[a] = true
		}
	}
	return ownership{isAsker: set, trustOwner: trustOwner}
}

// foreign reports whether f is someone other than the asker's.
//
// A replica of someone else's space — a share pushed in or a shared-space
// sweep, per the store.ViaKey marker, which is local trust state a fact
// can't spoof — is foreign unless the asker owns it. On a server, so is any
// fact whose owner isn't the asker: a teammate's fact shared into the
// asker's project gains a membership there, not a replica marker. An
// own-root pull brings both the asker's facts from their other machines
// and teammates' facts shared into the asker's root, so a pulled fact is
// foreign when it belongs to someone the asker isn't; with no asker
// known there is nothing to compare, and it counts as the asker's. Local
// writes are the asker's.
func (o ownership) foreign(f types.Fact) bool {
	switch f.Metadata[store.ViaKey] {
	case store.ViaWire, store.ViaSweep:
		p := f.Person()
		return p == "" || !o.isAsker[p]
	case store.ViaPull:
		p := f.Person()
		return len(o.isAsker) > 0 && p != "" && !o.isAsker[p]
	}
	return o.trustOwner && f.OwnerUser != "" && !o.isAsker[f.OwnerUser]
}

// name is how a foreign fact's owner is shown: their display name when
// known, else their account.
func (o ownership) name(f types.Fact, names func(string) string) string {
	p := f.Person()
	if p != "" && names != nil {
		if n := names(p); n != "" {
			return n
		}
	}
	return p
}

// fenceForeign returns facts with every fact that isn't the asker's cut
// down for the synthesis model: through fence, the caller's audience
// allowlist, when it has one, else just without provenance stamps. A
// stamp records where its owner was working — repository, branch,
// directory, machine — and the rest of a teammate's metadata (session
// ids, import bookkeeping, provenance ids) is theirs too: a reader's
// answer should rest on what the fact says and what its audience may
// see, nothing more. The slice is copied when anything changes; the
// facts it shares with the input are not modified.
func fenceForeign(facts []types.Fact, own ownership, fence func(map[string]string) map[string]string) []types.Fact {
	if fence == nil {
		fence = withoutStamps
	}
	var out []types.Fact
	for i, f := range facts {
		if !own.foreign(f) || len(f.Metadata) == 0 {
			continue
		}
		fenced := fence(f.Metadata)
		// The replica marker is local trust state, not the owner's
		// metadata: it is what marks the fact foreign at all, and
		// ownership is checked again on the fenced fact.
		if v := f.Metadata[store.ViaKey]; v != "" && fenced[store.ViaKey] == "" {
			if fenced == nil {
				fenced = map[string]string{}
			}
			fenced[store.ViaKey] = v
		}
		if len(fenced) == len(f.Metadata) {
			continue
		}
		if out == nil {
			out = append([]types.Fact(nil), facts...)
		}
		out[i].Metadata = fenced
	}
	if out == nil {
		return facts
	}
	return out
}

// withoutStamps returns meta minus its provenance stamps: meta itself
// when it has none, nil when nothing is left.
func withoutStamps(meta map[string]string) map[string]string {
	var out map[string]string
	n := 0
	for k, v := range meta {
		if types.IsStampKey(k) {
			continue
		}
		n++
		if out == nil {
			out = make(map[string]string, len(meta))
		}
		out[k] = v
	}
	if n == len(meta) {
		return meta
	}
	return out
}

// stampLine renders an own fact's capture provenance for the synthesis
// model, or "" when it has none:
//
//	github.com/acme/billing (branch fix/retry-cap) · on laptop · app: Q4 pricing
//
// The working directory stands in for the repository only when there is
// none. How the project was chosen is left out: it explains the project
// tag, which the model doesn't see.
func stampLine(f types.Fact) string {
	m := f.Metadata
	var parts []string
	where := m[types.StampRepo]
	if where == "" {
		where = m[types.StampDir]
	}
	if b := m[types.StampBranch]; b != "" {
		if where != "" {
			where += " (branch " + b + ")"
		} else {
			where = "branch " + b
		}
	}
	if where != "" {
		parts = append(parts, where)
	}
	host, cloud := m[types.StampHost], m[types.StampCloud]
	switch {
	case host != "" && cloud != "":
		parts = append(parts, "on "+host+" ("+cloud+")")
	case host != "":
		parts = append(parts, "on "+host)
	case cloud != "":
		parts = append(parts, "on "+cloud)
	}
	if ap := m[types.StampAppProject]; ap != "" {
		parts = append(parts, "app: "+ap)
	}
	return strings.Join(parts, " · ")
}
