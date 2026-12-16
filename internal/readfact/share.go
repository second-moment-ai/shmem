package readfact

// IsReadFact reports whether a fact is a read: it carries the label, or
// its content records a read (IsReadCapture). The content check finds
// reads stored before capture labelled them, and reads in imported
// transcripts, which no importer labels.
func IsReadFact(meta map[string]string, content string) bool {
	return IsRead(meta) || IsReadCapture(content)
}

// Shareable reports whether a fact may reach another account: be shared
// into a project, be nominated for sharing, or be read by someone else
// through a project shared with them. A read never may (see the package
// comment); its owner's own account and machines still get it through
// sync. Every sharing path asks this one question, so the rule lives here.
func Shareable(meta map[string]string, content string) bool { return !IsReadFact(meta, content) }

// CandidateSQL is a cheap SQL condition, over the content column of the
// row aliased %[1]s, that every read capture meets (IsReadCapture needs
// the word shmem or a read tool's name). Store queries use it to pick
// out the few rows worth checking in Go.
const CandidateSQL = `(instr(%[1]s.content, 'ask_memory') > 0 OR instr(%[1]s.content, 'recall_memory') > 0 OR instr(lower(%[1]s.content), 'shmem') > 0)`
