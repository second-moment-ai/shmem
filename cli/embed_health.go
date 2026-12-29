package cli

import (
	"fmt"
	"io"
	"strings"

	"github.com/second-moment-ai/shmem/internal/llm"
)

// checkedEmbedHealth is the embedder's health for status and install. With
// probe on, an HTTP embedder (Ollama, OpenAI) that looks fine on paper is
// asked to embed one string, so a server that is down or a key that is
// wrong shows here rather than at the first recall. POTION is local and
// not probed: loading it would wait on a download.
func checkedEmbedHealth(probe bool) llm.EmbedHealth {
	h := llm.EmbedHealthFromEnv()
	cfg := llm.EmbedConfigFromEnv()
	if h.Level != llm.EmbedOK || strings.EqualFold(cfg.Provider, "potion") {
		return h
	}
	if !probe {
		// Nothing was asked of the server: healthy on paper is all that
		// is known.
		h.Info = joinInfo("not checked (--no-probe)", h.Info)
		return h
	}
	e := llm.EmbedderFromEnv()
	if e == nil {
		return h
	}
	if probed, err := probeEmbedder(e, embedProbeTimeout); probed {
		llm.RecordEmbedResult(e.ModelID(), err)
		return llm.EmbedHealthFromEnv()
	}
	h.Level, h.Info = llm.EmbedNote, ""
	h.Problem = "no answer within " + embedProbeTimeout.String() + "; if it stays like this each recall waits up to " +
		llm.EmbedHTTPTimeout.String() + " per embedding call"
	return h
}

// EmbedStatusJSON is status --json's embed_status: the embedder's health
// for an agent to read. Level is ok, note or warn; warn means a setting
// the user chose can't apply and recall is keyword-only.
type EmbedStatusJSON struct {
	Level   string `json:"level"`
	Label   string `json:"label"`
	Message string `json:"message,omitempty"`
}

func embedStatusJSON(h llm.EmbedHealth) *EmbedStatusJSON {
	msg := h.Message()
	if h.Level == llm.EmbedOK {
		msg = h.Info
	}
	return &EmbedStatusJSON{Level: h.LevelName(), Label: h.Label, Message: msg}
}

func joinInfo(a, b string) string {
	if a == "" || b == "" {
		return a + b
	}
	return a + "; " + b
}

// plainEmbedLines is plain status's Embeds: line, and a fix line when a
// setting can't apply. Healthy reads as the label alone.
func plainEmbedLines(h llm.EmbedHealth) []string {
	switch h.Level {
	case llm.EmbedWarn:
		lines := []string{"! " + h.Label + " · " + h.Problem + "; " + llm.KeywordOnly}
		if h.Fix != "" {
			lines = append(lines, h.Fix+".")
		}
		return lines
	case llm.EmbedNote:
		if h.Label == "off" {
			return []string{h.Problem}
		}
		return []string{h.Label + " · " + h.Problem}
	}
	if h.Info != "" {
		return []string{h.Label + " · " + h.Info}
	}
	return []string{h.Label}
}

// printEmbedInstallLine is install's embeddings line, under "answers via":
// ✓ when the embedder works or its model is on its way, ! with the problem
// and the fix when a setting can't apply, and a quiet - for the rest (off,
// a default model that can't download, a server that didn't answer the
// probe in time).
func printEmbedInstallLine(w io.Writer, h llm.EmbedHealth) {
	switch {
	case h.Level == llm.EmbedWarn:
		fmt.Fprintf(w, "  %s %s\n", markWarn(), yellow("embeddings ("+h.Label+"): "+h.Problem))
		fmt.Fprintf(w, "    %s\n", yellow(llm.KeywordOnly+"."))
		if h.Fix != "" {
			fmt.Fprintf(w, "    %s\n", dim(h.Fix+"."))
		}
	case h.Label == "off":
		fmt.Fprintf(w, "  %s %s\n", dim("-"), dim("embeddings "+h.Problem))
	case h.Level == llm.EmbedNote && h.Pending:
		fmt.Fprintf(w, "  %s embeds via %s %s\n", markOK(), h.Label, dim("("+h.Problem+")"))
	case h.Level == llm.EmbedNote:
		fmt.Fprintf(w, "  %s %s\n", dim("-"), dim("embeddings ("+h.Label+"): "+h.Problem))
	case h.Info != "":
		fmt.Fprintf(w, "  %s embeds via %s %s\n", markOK(), h.Label, dim("("+h.Info+")"))
	default:
		fmt.Fprintf(w, "  %s embeds via %s\n", markOK(), h.Label)
	}
}
