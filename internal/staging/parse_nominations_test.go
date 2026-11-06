package staging

import "testing"

// The model's array is found among prose that cites facts as [N] or
// echoes "[]"; an answer that doesn't decode fails the scan (so it is
// retried) rather than reading as "nothing to nominate".
func TestParseNominationsAmongProse(t *testing.T) {
	for _, tc := range []struct {
		out     string
		want    int
		wantErr bool
	}{
		{out: "[]\n\nBoth facts [1] and [2] are already captured, so nothing new.", want: 0},
		{out: "Here you go:\n[{\"title\":\"t\",\"fact_indices\":[0]}]\nFact [0] is the only new one.", want: 1},
		{out: "I'd normally answer [] here, but fact [4] is new:\n[{\"title\":\"x\",\"fact_indices\":[4]}]", want: 1},
		{out: "[{\"title\":\"a\",\"fact_indices\":[],\"distill\":fal", wantErr: true},
		{out: "Nothing qualifies, so []. Though [{\"title\":\"broken\" fact_indices: [1]}]", wantErr: true},
		{out: "no array here", wantErr: true},
	} {
		noms, err := parseNominations(tc.out)
		if (err != nil) != tc.wantErr || len(noms) != tc.want {
			t.Errorf("parseNominations(%q) = %d nominations, %v; want %d, error %v", tc.out, len(noms), err, tc.want, tc.wantErr)
		}
	}
}
