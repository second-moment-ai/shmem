package projects

import (
	"strings"

	"github.com/second-moment-ai/shmem/internal/permissions"
)

// MirrorGrant records a grant made on the server in the local project
// directory too. Enforcement lives on the server; the local mirror is
// what the scoping filters and status displays read. owner is recorded
// when the project has no permissions file yet. Best-effort — a failed
// mirror never fails the grant.
func MirrorGrant(projectName, group, perm, owner string) {
	if _, err := CreateProject(projectName, ""); err != nil &&
		!strings.Contains(err.Error(), "already exists") {
		return
	}
	projectPath, err := GetProjectPath(projectName)
	if err != nil {
		return
	}
	perms, err := permissions.NormalizePerms(perm)
	if err != nil {
		return
	}
	pp, _ := permissions.LoadProjectPermissions(projectPath)
	if pp == nil {
		pp = &permissions.ProjectPermissions{Owner: owner}
	}
	updated := false
	for i := range pp.Grants {
		if pp.Grants[i].Group == group {
			pp.Grants[i].Perms = perms
			updated = true
			break
		}
	}
	if !updated {
		pp.Grants = append(pp.Grants, permissions.Grant{Group: group, Perms: perms})
	}
	_ = permissions.SaveProjectPermissions(projectPath, pp)
}

// RemoveGroupGrantMirrors drops the mirrored grants to a group from
// every local project, after the server deleted the group and its
// grants. Each name is matched as written: a bare name may be mirrored
// resolved or as given. Best-effort, like the mirror itself.
func RemoveGroupGrantMirrors(groups ...string) {
	infos, err := ListProjects()
	if err != nil {
		return
	}
	for _, info := range infos {
		for _, g := range groups {
			if g != "" {
				RemoveGrantMirror(info.Name, g)
			}
		}
	}
}

// RemoveGrantMirror drops a server grant from the local mirror (group
// "" = all grants). Best-effort, like MirrorGrant.
func RemoveGrantMirror(projectName, group string) {
	projectPath, err := GetProjectPath(projectName)
	if err != nil {
		return
	}
	pp, _ := permissions.LoadProjectPermissions(projectPath)
	if pp == nil {
		return
	}
	if group == "" {
		pp.Grants = nil
	} else {
		kept := pp.Grants[:0]
		for _, g := range pp.Grants {
			if g.Group != group {
				kept = append(kept, g)
			}
		}
		pp.Grants = kept
	}
	_ = permissions.SaveProjectPermissions(projectPath, pp)
}
