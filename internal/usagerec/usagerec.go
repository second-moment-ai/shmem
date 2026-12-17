// Package usagerec turns the read paths' own results (qa.Result,
// qa.Citation, recalled facts) into internal/usage rows. It is the bridge
// that keeps internal/usage free of store, qa and llm imports, so the
// status line's reader stays light.
package usagerec

import (
	"strings"

	"github.com/second-moment-ai/shmem/internal/caller"
	"github.com/second-moment-ai/shmem/internal/qa"
	"github.com/second-moment-ai/shmem/internal/stamps"
	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/types"
	"github.com/second-moment-ai/shmem/internal/usage"
)

// MCP client names, as reported in the handshake, mapped to the
// caller-agent labels hooks stamp, so a read and the hook runs of the
// same agent share one agent value (the cwd guess matches on it).
var clientAgents = map[string]string{
	"claude-code":           caller.ClaudeCode,
	"codex-mcp-client":      caller.Codex,
	"gemini-cli-mcp-client": caller.Gemini,
}

// AgentLabel is the agent value a read records: the hook label for a
// known MCP client name, else fallback (the reader's own agent), else the
// client name as given.
func AgentLabel(clientName, fallback string) string {
	if a, ok := clientAgents[clientName]; ok {
		return a
	}
	// Grok Build names its client after the server it connects to
	// ("grok-shell-shmem").
	if strings.HasPrefix(clientName, "grok-shell-") {
		return caller.Grok
	}
	if fallback != "" {
		return fallback
	}
	return clientName
}

// Ask fills r from a finished QA pipeline run: counts, timings,
// citations with their origin, and the abstain reason (no_facts when
// nothing was retrieved, uncited when facts were retrieved and none
// cited). The facts fed to the model are the read's retrievals rows,
// which the caller logs (FactStore.LogReadRetrievals).
func Ask(r *usage.Read, st *store.FactStore, res qa.Result) {
	if r == nil {
		return
	}
	r.NRetrieved = res.FactsConsulted
	r.NCited = len(res.Citations)
	r.RetrievalMs = usage.Ms(int64(res.RetrievalMs))
	r.SynthesisMs = usage.Ms(int64(res.SynthesisMs))
	r.Cites = Cites(st, res.Citations, r.Agent)
	switch {
	case res.FactsConsulted == 0:
		r.AbstainReason = usage.AbstainNoFacts
	case len(res.Citations) == 0:
		r.AbstainReason = usage.AbstainUncited
	default:
		r.AbstainReason = ""
	}
}

// Recall fills r from the facts a recall returned.
func Recall(r *usage.Read, facts []types.Fact) {
	if r == nil {
		return
	}
	r.NRetrieved = len(facts)
	if len(facts) == 0 {
		r.AbstainReason = usage.AbstainNoFacts
	} else {
		r.AbstainReason = ""
	}
}

// Cites maps an answer's citations to usage cites, with each fact's
// origin relative to the asker: other_person when the citation names a
// teammate, other_host when the fact was captured on another machine,
// other_agent when another agent captured it, else self. Facts that can't
// be loaded count as self.
func Cites(st *store.FactStore, cites []qa.Citation, agent string) []usage.Cite {
	if len(cites) == 0 {
		return nil
	}
	facts := map[string]types.Fact{}
	if st != nil {
		ids := make([]types.FactID, 0, len(cites))
		for _, c := range cites {
			ids = append(ids, types.FactID(c.FactID))
		}
		if got, err := st.GetMany(ids); err == nil {
			for _, f := range got {
				facts[string(f.ID)] = f
			}
		}
	}
	host := stamps.Host()
	out := make([]usage.Cite, 0, len(cites))
	for _, c := range cites {
		origin := usage.OriginSelf
		f, ok := facts[c.FactID]
		switch {
		case c.From != "":
			origin = usage.OriginOtherPerson
		case ok && host != "" && f.Metadata[types.StampHost] != "" && f.Metadata[types.StampHost] != host:
			origin = usage.OriginOtherHost
		case ok && agent != "" && f.CallerAgent != "" && f.CallerAgent != agent:
			origin = usage.OriginOtherAgent
		}
		out = append(out, usage.Cite{N: c.N, FactID: c.FactID, Origin: origin})
	}
	return out
}
