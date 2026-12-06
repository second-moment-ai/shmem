package qa

import (
	"os"
	"sort"
	"strings"

	"github.com/second-moment-ai/shmem/internal/types"
	"github.com/second-moment-ai/shmem/internal/warn"
)

// ReaderOrderEnv chooses the order the answering model reads the facts
// in (ReaderOrder gives the values). It changes only the order: the same
// facts reach the model either way.
const ReaderOrderEnv = "SHMEM_QA_READER_ORDER"

// ReaderOrder is the order Ask lays the facts out in for the answering
// model.
type ReaderOrder string

const (
	// ReaderOrderDate groups facts by date, then by conversation, both in
	// time order. The ranking decides which facts are sent, not where
	// they appear.
	ReaderOrderDate ReaderOrder = "date"
	// ReaderOrderRank keeps the conversation groups, each headed by its
	// own date, and puts the groups in ranking order: a group sits where
	// its best-ranked fact ranks. Inside a group facts stay in
	// conversation order, so a reply still follows the turn it answers,
	// and every fact keeps its date (in the header) and time (on the
	// line), so time questions stay answerable.
	ReaderOrderRank ReaderOrder = "rank"
	// ReaderOrderRankLinkedLast is ReaderOrderRank with the facts that
	// entered the budget through identifier links moved to the end, in
	// groups of their own, and the other facts ordered as they ranked
	// before the links ran.
	ReaderOrderRankLinkedLast ReaderOrder = "rank-linked-last"
)

// readerOrderFromEnv reads ReaderOrderEnv. Empty is ReaderOrderDate; an
// invalid value warns and keeps it.
func readerOrderFromEnv() ReaderOrder {
	v := ReaderOrder(strings.ToLower(strings.TrimSpace(os.Getenv(ReaderOrderEnv))))
	switch v {
	case "":
		return ReaderOrderDate
	case ReaderOrderDate, ReaderOrderRank, ReaderOrderRankLinkedLast:
		return v
	}
	warn.Warnf("config", "%s=%q is not %s, %s or %s; using %s", ReaderOrderEnv, string(v),
		ReaderOrderDate, ReaderOrderRank, ReaderOrderRankLinkedLast, ReaderOrderDate)
	return ReaderOrderDate
}

// layout is how formatContext orders the groups it renders. The zero
// value is the date layout.
type layout struct {
	// rank puts the groups in the order their first fact appears in the
	// input, each headed by its own date, in place of by date then time.
	rank bool
	// tail holds facts that go in groups of their own after all the
	// others (rank only).
	tail map[types.FactID]bool
}

// layoutFor returns the facts in the order to format them and the layout
// that keeps that order. preRank gives each fact's place before the
// identifier links ran and entered the facts they brought into the
// budget; both are read only for ReaderOrderRankLinkedLast.
func layoutFor(order ReaderOrder, facts []types.Fact, preRank map[types.FactID]int, entered []types.FactID) ([]types.Fact, layout) {
	switch order {
	case ReaderOrderRank:
		return facts, layout{rank: true}
	case ReaderOrderRankLinkedLast:
		if len(entered) == 0 {
			return facts, layout{rank: true}
		}
		return linkedLast(facts, preRank, entered)
	}
	return facts, layout{}
}

// linkedLast moves the entered facts to the end, in their order, and puts
// the rest back in their order before the links (preRank). When one of
// the rest has no place in preRank (a self-question's sample of the
// asker's own facts, put first after the links), the rest keep the order
// they arrived in.
func linkedLast(facts []types.Fact, preRank map[types.FactID]int, entered []types.FactID) ([]types.Fact, layout) {
	in := make(map[types.FactID]bool, len(entered))
	for _, id := range entered {
		in[id] = true
	}
	var own, tail []types.Fact
	tailSet := make(map[types.FactID]bool, len(entered))
	ranked := true
	for _, f := range facts {
		if in[f.ID] {
			tail = append(tail, f)
			tailSet[f.ID] = true
			continue
		}
		if _, ok := preRank[f.ID]; !ok {
			ranked = false
		}
		own = append(own, f)
	}
	if ranked {
		sort.SliceStable(own, func(i, j int) bool { return preRank[own[i].ID] < preRank[own[j].ID] })
	}
	out := make([]types.Fact, 0, len(facts))
	out = append(append(out, own...), tail...)
	if len(tailSet) == 0 {
		tailSet = nil
	}
	return out, layout{rank: true, tail: tailSet}
}

// rankOrderNote tells the model the groups are not in time order.
const rankOrderNote = `(Groups below are ordered by relevance to the question, most relevant first, not by time. Each group's header gives its date.)`
