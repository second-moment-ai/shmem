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
// read capture, or a fact a development build labelled under OldKey, as
// it is written (LabelCapture), and labelled the reads written before
// the label existed, or under OldKey, once, on upgrade.
func Shareable(meta map[string]string) bool { return !IsRead(meta) }

// LabelCapture returns meta with the read label added when content is a
// read capture (IsReadCapture) that lacks it and holds no other kind
// (see Label), on a copy of meta rather than the caller's map; otherwise
// meta itself. The store applies it to every fact it writes, whatever
// wrote it (a capture, an import, sync from an older client,
// add_memory), so detection from content happens once, at the write,
// and every later check reads the label.
//
// It also moves the label off its earlier key (OldKey): a fact labelled
// shmem_kind=read by a development build is a read whatever its content
// (that build's hook labelled a typed `shmem ask` too), and gets the
// label under Key in its place, unless its kind holds a value, which
// stays the caller's as above. That way a fact such a build writes or
// syncs in after the store's one-time relabel is labelled like the ones
// before it. Caller-facing writes refuse shmem_kind=read
// (types.CheckClientMeta), so only shmem's own writes reach this with
// it: replication, sync, and a snapshot import.
func LabelCapture(meta map[string]string, content string) map[string]string {
	old := meta[OldKey] == Kind
	if !old && (meta[Key] != "" || !IsReadCapture(content)) {
		return meta
	}
	meta = maps.Clone(meta)
	delete(meta, OldKey)
	return Label(meta)
}

// IsReadFact reports whether the store treats a fact with this metadata
// and content as a read: it carries the label, or LabelCapture would put
// it on at the write. It is for code that reads facts the store may not
// have labelled yet; everything else reads the label (IsRead).
func IsReadFact(meta map[string]string, content string) bool {
	return IsRead(LabelCapture(meta, content))
}
