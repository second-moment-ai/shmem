package store

import "time"

// openBudget is how long one store open may spend, in all, on the paced
// background work it does after the schema is in place: the side-table
// backfills (fact_session, fact_message, log ts_ms) and the log retention
// prune. They share it, so an open that finds several of them pending
// spends at most about this long rather than this long each; what does not
// fit is left to the next open. Variable so tests can change it.
var openBudget = 400 * time.Millisecond

// openPace is one open's share of openBudget, passed to every paced step.
//
// A batch counts as work unless its step reports it light (light): a
// probe that found nothing to do, or a range holding no rows. Light
// batches take no budget and need no yield after them, so a fresh store,
// whose every backfill is scheduled and empty, opens without sleeping.
type openPace struct {
	deadline time.Time
	worked   int  // batches that did work
	lastWork bool // the latest batch did work
}

// paceSleep is the yield's sleep. Variable so tests can count them.
var paceSleep = time.Sleep

func newOpenPace() *openPace {
	return &openPace{deadline: time.Now().Add(openBudget)}
}

// next reports whether another batch may run. Once any batch has done
// work, a batch may start only before the deadline, and one that follows
// a working batch first sleeps yield, so a process waiting for the write
// lock gets it between batches (see factSessionBatch); a batch whose sleep
// would end past the deadline does not start. The open's first working
// batch always runs, so pending work always moves forward.
func (p *openPace) next(yield time.Duration) bool {
	if p.worked > 0 {
		var wait time.Duration
		if p.lastWork {
			wait = yield
		}
		if !time.Now().Add(wait).Before(p.deadline) {
			return false
		}
		if wait > 0 {
			paceSleep(wait)
		}
	}
	p.worked++
	p.lastWork = true
	return true
}

// light marks the batch next just allowed as having done no work. A nil
// p (an unpaced caller) ignores it.
func (p *openPace) light() {
	if p != nil && p.lastWork {
		p.lastWork = false
		p.worked--
	}
}

// spent reports whether the budget is used up, for steps that check
// before doing anything at all.
func (p *openPace) spent() bool {
	return p.worked > 0 && !time.Now().Before(p.deadline)
}
