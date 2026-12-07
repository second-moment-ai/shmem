package staging

import (
	"fmt"
	"strings"

	"github.com/second-moment-ai/shmem/internal/shares"
)

// RetargetResult reports what Retarget did. From and To are where
// sharing the nomination sent it before and after, resolved ("" only
// when there is no default target to resolve to). Override is the
// target now stored for it: "" when it is back on its own.
type RetargetResult struct {
	ID       string `json:"id"`
	From     string `json:"from"`
	To       string `json:"to"`
	Override string `json:"target_override"`
	// Unchanged is set when the nomination already went to To, so
	// nothing was stored or recorded.
	Unchanged bool `json:"unchanged,omitempty"`
}

// Retarget aims a nomination awaiting review at another target: where
// sharing it sends it when no target is given, from every surface. to
// is the target, already in its own-account spelling (see
// sharing.Publisher.OwnTarget); defaultTarget is the user's default
// target, so that aiming a nomination back at where it would go on its
// own clears the choice instead of storing it. An empty to clears it
// too. norm puts a stored target in the own-account spelling, as the
// scan does before it dedups (stored items can name the user's own
// account as owner); nil leaves targets as they are.
//
// The nomination's own target (Item.Target) is never changed: a scan
// dedups on it. A move that would give the same facts two nominations
// for one target is refused, naming the one already there.
//
// Each change is recorded in the private ledger, like a discard.
func Retarget(root, id, to, defaultTarget string, norm func(string) string, actorUser, actorAgent string) (RetargetResult, error) {
	res := RetargetResult{ID: id}
	ib, err := Open(root)
	if err != nil {
		return res, err
	}
	defer ib.Close()
	it, err := ib.Get(id)
	if err != nil {
		return res, err
	}
	if it.Status != StatusStaged {
		return res, fmt.Errorf("%s is %s, not awaiting review", id, it.Status)
	}
	resolve := func(t string) string {
		if t == "" {
			t = defaultTarget
		}
		if norm != nil && t != "" {
			t = norm(t)
		}
		return t
	}
	own := resolve(it.Target)
	res.From = resolve(it.Aim())

	if to = strings.TrimSpace(to); to != "" && norm != nil {
		to = norm(to)
	}
	override := to
	if to == "" || to == own {
		override = ""
	}
	res.To = own
	if override != "" {
		res.To = override
	}
	res.Override = override
	if res.To == res.From {
		res.Unchanged = true
		return res, nil
	}

	pending, err := ib.List(StatusStaged)
	if err != nil {
		return res, err
	}
	span := spanHash(it.SourceIDs)
	for _, o := range pending {
		if o.ID != it.ID && spanHash(o.SourceIDs) == span && resolve(o.Aim()) == res.To {
			return res, fmt.Errorf("these facts are already nominated for %s as %s", res.To, o.ID)
		}
	}

	r, err := ib.db.Exec(`UPDATE items SET target_override = ? WHERE id = ? AND status = ?`, override, id, StatusStaged)
	if err != nil {
		return res, err
	}
	if n, _ := r.RowsAffected(); n == 0 {
		return res, fmt.Errorf("%s is no longer awaiting review", id)
	}

	_, err = shares.AppendUnder(root, shares.Entry{
		ActorUser:  actorUser,
		ActorAgent: actorAgent,
		Action:     shares.ActionNominationRetarget,
		Unit:       shares.UnitFact,
		Selector:   id,
		SourceIDs:  it.SourceIDs,
		Refs:       map[string]string{"title": it.Title, "rule": it.Rule, "from": res.From, "to": res.To},
	})
	return res, err
}
