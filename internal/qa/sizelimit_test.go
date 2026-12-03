package qa

import (
	"strings"
	"testing"
)

func TestParseSizeLimit(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want *SizeLimit
		bad  bool
	}{
		{"", nil, false},
		{"2000", &SizeLimit{Chars: 2000, Mode: SizeLimitRelevant, BudgetPct: 100}, false},
		{"1000:head", &SizeLimit{Chars: 1000, Mode: SizeLimitHead, BudgetPct: 100}, false},
		{"4000:headrel:150", &SizeLimit{Chars: 4000, Mode: SizeLimitHeadRelevant, BudgetPct: 150}, false},
		{"0", nil, true},
		{"2000:tail", nil, true},
		{"2000:rel:0", nil, true},
		{"1:2:3:4", nil, true},
	} {
		got, err := ParseSizeLimit(tc.in)
		if tc.bad {
			if err == nil {
				t.Errorf("%q: want an error", tc.in)
			}
			continue
		}
		if err != nil {
			t.Fatalf("%q: %v", tc.in, err)
		}
		if (got == nil) != (tc.want == nil) || (got != nil && *got != *tc.want) {
			t.Errorf("%q: got %+v, want %+v", tc.in, got, tc.want)
		}
	}
}

func TestSizeLimitCut(t *testing.T) {
	filler := strings.Repeat("lorem ipsum dolor sit amet ", 400)
	content := "HEADLINE first words " + filler + " the zebracorn deploy failed " + filler
	q := "why did the zebracorn deploy fail?"
	for _, mode := range []string{SizeLimitRelevant, SizeLimitHead, SizeLimitHeadRelevant} {
		sl := &SizeLimit{Chars: 1000, Mode: mode, BudgetPct: 100}
		got := sl.cut(q, content)
		if len(got) > 1000+16 {
			t.Errorf("%s: kept %d chars, want about 1000", mode, len(got))
		}
		if mode != SizeLimitRelevant && !strings.HasPrefix(got, "HEADLINE") {
			t.Errorf("%s: head not kept", mode)
		}
		if mode != SizeLimitHead && !strings.Contains(got, "zebracorn") {
			t.Errorf("%s: matching passage not kept", mode)
		}
		if short := sl.cut(q, "short fact"); short != "short fact" {
			t.Errorf("%s: a short fact changed", mode)
		}
	}
	if (*SizeLimit)(nil).scaleBudget(120) != 120 || (&SizeLimit{Chars: 1, BudgetPct: 150}).scaleBudget(120) != 180 {
		t.Error("scaleBudget")
	}
}
