package types

import (
	"net/url"
	"strings"
)

// PermalinkPath is the path prefix of a fact's permalink on a shmem
// server: <server>/f/<fact id>.
const PermalinkPath = "/f/"

// FactIDFromRef returns the fact id that ref names: a bare id, a fact
// permalink (https://<server>/f/<id>), the server's fact API URL
// (/v1/facts/<id>), or a local dashboard link (…/#/fact/<id>). Anything
// else, including a nomination id, comes back trimmed and unchanged, for
// the caller to resolve or refuse as before.
func FactIDFromRef(ref string) string {
	ref = strings.TrimSpace(ref)
	// Slack wraps links as <url> or <url|label>.
	if strings.HasPrefix(ref, "<") && strings.HasSuffix(ref, ">") {
		ref = strings.TrimSuffix(strings.TrimPrefix(ref, "<"), ">")
		if i := strings.IndexByte(ref, '|'); i >= 0 {
			ref = ref[:i]
		}
	}
	if ValidFactID(ref) || !strings.Contains(ref, "/") {
		return ref
	}
	u, err := url.Parse(ref)
	if err != nil {
		return ref
	}
	for _, path := range []string{u.Path, u.Fragment} {
		path = strings.TrimSuffix(path, "/")
		for _, prefix := range []string{PermalinkPath, "/v1/facts/", "/fact/"} {
			if i := strings.LastIndex(path, prefix); i >= 0 {
				if id := path[i+len(prefix):]; ValidFactID(id) {
					return id
				}
			}
		}
	}
	return ref
}

// Permalink is the permalink of fact id on the server at base (a URL
// with a scheme and host, such as https://shmem.example.com). It is ""
// when base is "".
func Permalink(base, id string) string {
	if base == "" || id == "" {
		return ""
	}
	return strings.TrimSuffix(base, "/") + PermalinkPath + id
}
