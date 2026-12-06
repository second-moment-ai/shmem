package qa

import (
	"crypto/sha256"
	"fmt"
	"strings"
	"testing"
)

// assembleDefaultHashes are the SHA-256 digests of the reader prompt for
// question "Q?", context "CTX" and date 2026/01/02, taken before Assemble
// existed. The production prompt (nil or empty Experiment) must not move.
var assembleDefaultHashes = []struct {
	qt      QuestionType
	concise bool
	sum     string
}{
	{"temporal", false, "6d657aba1cc478e6e2196b3158b8edb4d92338e8162819f28151faeedce02c11"},
	{"temporal", true, "6d657aba1cc478e6e2196b3158b8edb4d92338e8162819f28151faeedce02c11"},
	{"aggregative", false, "f87ed35c4072d31a71c7fb7934848089ba177191d8fb9772d20abe49c8ff8e81"},
	{"aggregative", true, "f87ed35c4072d31a71c7fb7934848089ba177191d8fb9772d20abe49c8ff8e81"},
	{"knowledge-update", false, "9517fca140d360f73053acbc375e3a1eacaaacf745fde9a7543b14a85b1c6de7"},
	{"knowledge-update", true, "be26e7fddad2eecfd3eeaed70316738bf6e75c6a4e87766c5bdffed4c10cca49"},
	{"preference", false, "d75104b85843dd4a92ba2213ede4fbe014f88ed9709c25d936da8976c095c54b"},
	{"preference", true, "cdcbab6ef1336249ba2e26061ee9f1c00b55a230a100f8da4d105aa35404169e"},
	{"self", false, "02dad08ce2c6eb0a4a945b2101c77e6ad54acf51d0542d9e8e76aa0c9baa124b"},
	{"self", true, "b0c5d8989b9d8701faa3d028b129617ebf94bbe38809772afd7ec33938544381"},
	{"default", false, "02dad08ce2c6eb0a4a945b2101c77e6ad54acf51d0542d9e8e76aa0c9baa124b"},
	{"default", true, "b0c5d8989b9d8701faa3d028b129617ebf94bbe38809772afd7ec33938544381"},
}

func TestAssembleDefaultPromptUnchanged(t *testing.T) {
	for _, c := range assembleDefaultHashes {
		for _, e := range []*Experiment{nil, {}} {
			p := e.stripAntiRefusal(BuildCitedPrompt("Q?", "CTX", c.qt, "2026/01/02", c.concise))
			if got := fmt.Sprintf("%x", sha256.Sum256([]byte(p))); got != c.sum {
				t.Errorf("%s concise=%v exp=%v: prompt changed (%s)", c.qt, c.concise, e, got)
			}
		}
	}
}

func TestAssembleRewrite(t *testing.T) {
	if !strings.Contains(antiRefusalClause, "\n\n"+assembleParagraph) || !strings.HasSuffix(antiRefusalClause, assembleParagraph) {
		t.Fatal("assembleParagraph is not antiRefusalClause's second paragraph")
	}
	first := antiRefusalClause[:len(antiRefusalClause)-len(assembleParagraph)-2]
	for _, qt := range []QuestionType{QuestionTemporal, QuestionAggregative, QuestionKnowledgeUpdate, QuestionPreference, QuestionDefault} {
		full := BuildCitedPrompt("Q?", "CTX", qt, "2026/01/02", true)
		narrow := (&Experiment{Assemble: AssembleNarrow}).stripAntiRefusal(full)
		if strings.Contains(narrow, assembleParagraph) || !strings.Contains(narrow, first+"\n\n"+assembleNarrowParagraph) {
			t.Errorf("%s narrow: paragraph not swapped", qt)
		}
		if strings.Replace(narrow, assembleNarrowParagraph, assembleParagraph, 1) != full {
			t.Errorf("%s narrow: changed more than the paragraph", qt)
		}
		scoped := (&Experiment{Assemble: AssembleScoped}).stripAntiRefusal(full)
		if strings.Replace(scoped, assembleScopedParagraph, assembleParagraph, 1) != full || strings.Contains(scoped, assembleParagraph) {
			t.Errorf("%s scoped: paragraph not swapped, or more changed", qt)
		}
		drop := (&Experiment{Assemble: AssembleDrop}).stripAntiRefusal(full)
		if strings.Contains(drop, "The exception is") || !strings.Contains(drop, first) {
			t.Errorf("%s drop: paragraph not removed", qt)
		}
		if len(full)-len(drop) != len(assembleParagraph)+2 {
			t.Errorf("%s drop: removed %d bytes, want %d", qt, len(full)-len(drop), len(assembleParagraph)+2)
		}
	}
	for _, v := range []string{"", "narrow", "drop", "scoped", " narrow "} {
		if _, err := ParseAssemble(v); err != nil {
			t.Errorf("ParseAssemble(%q): %v", v, err)
		}
	}
	if _, err := ParseAssemble("1"); err == nil {
		t.Error("ParseAssemble(1): no error")
	}
}
