package store

import "testing"

func TestNewerRelease(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{
		{"v1.2.4", "v1.2.3", true},
		{"1.3.0", "v1.2.9", true},
		{"v2.0.0 (abc1234)", "v1.9.9", true},
		{"v1.2.3", "v1.2.3", false},
		{"v1.2.3-5-gabc1234", "v1.2.3", false},
		{"v1.2.3", "v1.2.4", false},
		{"dev", "v1.2.3", false},
		{"v1.2.4", "dev", false},
		{"", "v1.2.3", false},
		{"v1.2", "v1.1.0", false},
	} {
		if got := newerRelease(c.a, c.b); got != c.want {
			t.Errorf("newerRelease(%q, %q) = %v, want %v", c.a, c.b, got, c.want)
		}
	}
}
