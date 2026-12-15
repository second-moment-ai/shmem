package readfact

// Shareable reports whether a fact with this metadata may reach another
// account: be shared into a project, be nominated for sharing, or be read
// by someone else through a project shared with them. A read never may
// (see the package comment); its owner's own account and machines still
// get it through sync. Every sharing path asks this one question, so the
// rule lives here.
func Shareable(meta map[string]string) bool { return !IsRead(meta) }
