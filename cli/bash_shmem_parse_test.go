package cli

import (
	"reflect"
	"testing"
)

// Each invocation yields the question its read recorded; one the shell
// computes yields ""; one that makes no read yields nothing.
func TestBashReadQueries(t *testing.T) {
	for _, tc := range []struct {
		cmd  string
		want []string
	}{
		{`shmem ask "what did we decide?"`, []string{"what did we decide?"}},
		{`shmem ask -v what did we decide`, []string{"what did we decide"}},
		{`shmem ask "$(cat q.txt)"`, []string{""}},
		{`shmem ask "a"; shmem query b`, []string{"a", "b"}},
		{`shmem ask --help`, nil},
		{`shmem query -h`, nil},
		{`shmem ask`, nil},
		{`shmem ask -v`, nil},
		{`shmem ask --no-such-flag q`, nil},
		{`shmem ask --help; shmem ask "a"`, []string{"a"}},
		{`shmem ask "$Q" --help`, nil},
		{`shmem ask --project "$P"`, nil},
		{`shmem ask --project "$P" "$Q"`, []string{""}},
		{`shmem ask -n "$N" "how do we deploy"`, []string{""}},
		{`shmem query --limit "$L" foo`, []string{""}},
		{`shmem ask --project="$P"`, nil},
		{`shmem query -p"$P"`, nil},
		{`shmem ask --project="$P" q`, []string{""}},
		{`shmem ask -v"$X" q`, []string{""}},
		{`echo "shmem ask x"`, nil},
	} {
		if got := bashReadQueries(tc.cmd); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("bashReadQueries(%q) = %q, want %q", tc.cmd, got, tc.want)
		}
	}
}
