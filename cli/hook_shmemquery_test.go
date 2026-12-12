package cli

import "testing"

// A `shmem ask` / `shmem query` in command position on the command's line
// is the agent reading its own memory, and is not captured; a mention of
// the words anywhere else is.
func TestIsShmemQueryInvocation_CommandPosition(t *testing.T) {
	for _, tc := range []struct {
		content string
		want    bool
	}{
		{"[Bash] shmem ask \"what did we decide?\"\nanswer", true},
		{"[Bash] shmem query pagination\n3 results", true},
		{"shmem ask what did we decide", true},
		{"[Bash] cd work && shmem query \"heron logo\"\n20 results", true},
		{"[Bash] cd sub; shmem ask q", true},
		{"[Bash] ./bin/shmem ask q", true},
		{"[Bash] /usr/local/bin/shmem query q", true},
		{"[Bash] SHMEM_ROOT=/tmp/x shmem query q", true},
		{"[Bash] (cd sub && shmem ask q)", true},
		{"[Bash] false || shmem query q", true},
		{"[Bash] shmem add \"we chose SQLite\"", false},
		{"[Bash] echo \"run shmem ask to recall\"", false},
		{"[Bash] grep -rn \"shmem query\" docs/", false},
		{"[Bash] ls\nthen I ran: cd x && shmem ask q", false},
		{"[Bash] shmemctl ask q", false},
		{"[Edit] docs/shmem.md", false},
		// Separators inside quotes do not start a command.
		{"[Bash] grep \"a|shmem ask x\" notes.md", false},
		{"[Bash] echo 'done; shmem query y'", false},
		{"[Bash] cd \"/tmp/my dir\" && \"/opt/My Tools/shmem\" ask q", true},
		{"[Bash] cd x && shmem-mcp query q", false},
		{"[Bash] make & shmem query q", true},
		// Prose keeps the old start-of-text rule.
		{"Why does `cd sub && shmem query x` return nothing?\nmore", false},
		{"| shmem ask | answers |\n|---|---|", false},
		{"Checking memory first (shmem ask \"retry policy\")", false},
	} {
		if got := isShmemQueryInvocation(tc.content); got != tc.want {
			t.Errorf("isShmemQueryInvocation(%q) = %v, want %v", tc.content, got, tc.want)
		}
	}
}
