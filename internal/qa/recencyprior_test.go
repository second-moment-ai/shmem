package qa

import (
	"testing"
	"time"
)

func TestParseRecencyPrior(t *testing.T) {
	if rp, err := ParseRecencyPrior(""); rp != nil || err != nil {
		t.Errorf("empty: %+v, %v", rp, err)
	}
	rp, err := ParseRecencyPrior("24h:0.25:last+latest")
	if err != nil || rp.HalfLife != 24*time.Hour || rp.OtherWeight != 0.25 || rp.Detector != RecencyPriorLastLatest {
		t.Errorf("full form: %+v, %v", rp, err)
	}
	if rp, err := ParseRecencyPrior("6h"); err != nil || rp.Detector != RecencyPriorLast || rp.OtherWeight != 0 {
		t.Errorf("short form: %+v, %v", rp, err)
	}
	for _, bad := range []string{"0h", "x", "24h:2", "24h:-1", "24h:0:other", "24h:0:last:1"} {
		if _, err := ParseRecencyPrior(bad); err == nil {
			t.Errorf("%q: no error", bad)
		}
	}
}

func TestExperimentRecencyPrior(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	recent := "what was the last thing we did"
	latest := "what is the current setting"
	other := "how does the cache key work"

	route := func(e *Experiment, q string) (bool, float64) {
		tg := e.router().Route(q)
		rx := e.recallForTarget(tg, now)
		if rx == nil || rx.RecencyHalfLife == 0 {
			return tg.RecentWork, 0
		}
		if !rx.RecencyNow.Equal(now) || rx.RecencyHalfLife != time.Hour {
			t.Errorf("%q: recall experiment %+v", q, rx)
		}
		return tg.RecentWork, rx.RecencyWeight
	}

	last := &Experiment{RecencyPrior: &RecencyPrior{HalfLife: time.Hour, Detector: RecencyPriorLast}}
	for q, want := range map[string]float64{recent: 1, latest: 0, other: 0} {
		if _, w := route(last, q); w != want {
			t.Errorf("last: %q weight %v, want %v", q, w, want)
		}
	}
	both := &Experiment{RecencyPrior: &RecencyPrior{HalfLife: time.Hour, OtherWeight: 0.25, Detector: RecencyPriorLastLatest}}
	for q, want := range map[string]float64{recent: 1, latest: 1, other: 0.25} {
		if _, w := route(both, q); w != want {
			t.Errorf("last+latest: %q weight %v, want %v", q, w, want)
		}
	}
	if (&Experiment{}).recallForTarget((&Experiment{}).router().Route(recent), now) != nil {
		t.Error("zero experiment set a recall experiment")
	}
}
