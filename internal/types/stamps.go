package types

import "strings"

// Provenance stamps: metadata recorded on a captured fact describing where
// it was captured. They belong to the fact's owner. They sync to the owner's
// own server copy like any other metadata, but never travel with a shared
// copy: they are not among the keys that cross accounts (see MetaTravelOf
// in metakeys.go, read by store.TravelsEntry).
const (
	// StampPrefix starts every provenance stamp key.
	StampPrefix = "stamp_"

	// StampRepo is the normalized origin of the git repository the capture
	// happened in ("github.com/acme/billing"), or the repository's root
	// directory ("~/src/notes") when it has no remote.
	StampRepo = "stamp_repo"
	// StampBranch is the checked-out branch; absent when HEAD is detached.
	StampBranch = "stamp_branch"
	// StampDir is the agent's working directory, home-relative ("~/src/x").
	StampDir = "stamp_dir"
	// StampHost is the short hostname of the machine that captured the fact.
	StampHost = "stamp_host"
	// StampCloud names the hosted agent environment, when one is detected.
	StampCloud = "stamp_cloud"
	// StampProjectSource says how the fact's shmem project was chosen:
	// "marker", "env", or "fallback".
	StampProjectSource = "stamp_project_source"
	// StampAppProject is the Claude app project the agent reported it was
	// working in.
	StampAppProject = "stamp_app_project"
)

// IsStampKey reports whether a metadata key is a provenance stamp.
func IsStampKey(k string) bool { return strings.HasPrefix(k, StampPrefix) }
