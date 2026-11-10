package llm

import (
	"regexp"
	"strconv"
)

// modelVersion is a model id split into its family (provider line and tier,
// e.g. "claude-haiku" or "google/gemini-flash") and a major.minor version.
type modelVersion struct {
	family       string
	major, minor int
}

// Model id shapes whose versions can be compared. Each captures an optional
// "vendor/" prefix (OpenRouter), the parts naming the family, and
// major/minor. Dated snapshots, previews and other suffixed ids are left
// unmatched on purpose: they are not candidates for a default.
var (
	// claude-haiku-4-5-20251001, claude-haiku-5-5, claude-opus-5
	claudeIDPattern = regexp.MustCompile(`^([a-z0-9-]+/)?claude-([a-z]+)-(\d+)(?:-(\d{1,2}))?(?:-\d{8})?$`)
	// gemini-2.5-flash, gemini-3.0-flash-lite, google/gemini-2.5-flash
	geminiIDPattern = regexp.MustCompile(`^([a-z0-9-]+/)?gemini-(\d+)(?:\.(\d+))?-([a-z]+(?:-[a-z]+)*)$`)
	// gpt-5.6-terra, gpt-6-luna
	gptIDPattern = regexp.MustCompile(`^([a-z0-9-]+/)?gpt-(\d+)(?:\.(\d+))?-([a-z]+)$`)
)

func parseModelVersion(id string) (modelVersion, bool) {
	atoi := func(s string) int { n, _ := strconv.Atoi(s); return n }
	if m := claudeIDPattern.FindStringSubmatch(id); m != nil {
		return modelVersion{m[1] + "claude-" + m[2], atoi(m[3]), atoi(m[4])}, true
	}
	if m := geminiIDPattern.FindStringSubmatch(id); m != nil {
		return modelVersion{m[1] + "gemini-" + m[4], atoi(m[2]), atoi(m[3])}, true
	}
	if m := gptIDPattern.FindStringSubmatch(id); m != nil {
		return modelVersion{m[1] + "gpt-" + m[4], atoi(m[2]), atoi(m[3])}, true
	}
	return modelVersion{}, false
}

// NewerInFamily returns the ids in served that belong to model's family and
// carry a higher version: for "claude-haiku-4-5-20251001", a served
// "claude-haiku-5-5" but not "claude-sonnet-6". An id whose shape it doesn't
// recognize (Ollama tags, for one) never has anything newer.
func NewerInFamily(model string, served []string) []string {
	cur, ok := parseModelVersion(model)
	if !ok {
		return nil
	}
	var newer []string
	for _, id := range served {
		v, ok := parseModelVersion(id)
		if !ok || v.family != cur.family {
			continue
		}
		if v.major > cur.major || (v.major == cur.major && v.minor > cur.minor) {
			newer = append(newer, id)
		}
	}
	return newer
}
