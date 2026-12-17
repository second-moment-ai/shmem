package readfact

import "maps"

// Shareable reports whether a fact with this metadata may reach another
// account: be shared into a project, be nominated for sharing, or be read
// by someone else through a project shared with them. A read never may
// (see the package comment); its owner's own account and machines still
// get it through sync. Every sharing path asks this one question, so the
// rule lives here.
//
// It reads the label alone. Every read carries it: the store labels a
// read capture as it is written (LabelCapture), and labelled the reads
// written before the label existed once, on upgrade.
func Shareable(meta map[string]string) bool { return !IsRead(meta) }

// LabelCapture returns meta with the read label added when content is a
// read capture (IsReadCapture) that lacks it and holds no other kind
// (see Label), on a copy of meta rather than the caller's map; otherwise
// meta itself. The store applies it
// to every fact it writes, whatever wrote it (a capture, an import,
// sync from an older client, add_memory), so detection from content
// happens once, at the write, and every later check reads the label.
func LabelCapture(meta map[string]string, content string) map[string]string {
	if meta[Key] != "" || !IsReadCapture(content) {
		return meta
	}
	return Label(maps.Clone(meta))
}
