package accountdelete

import "fmt"

// keysReplaceable refuses, before anything is changed, a keys.json that
// revoking keys can't rewrite: one mounted on its own over the server
// root, as the Kubernetes chart mounts its keys Secret. Rewriting it
// renames a new file over the mount point, which the kernel refuses.
func keysReplaceable(path string) error {
	apart, err := mountedApart(path)
	if err != nil || !apart {
		return err
	}
	return fmt.Errorf("%s is mounted from outside the server root, so its keys can't be revoked in place: "+
		"revoke the account's keys in the file it is mounted from (on Kubernetes, the keys Secret: "+
		"shmem-mcp keys revoke <id> --root <dir>, then update the Secret and restart the pod), "+
		"then run this again; nothing has been deleted", path)
}

// mountedApart is a variable so tests can stand in for a mount.
var mountedApart = fileMountedApart
