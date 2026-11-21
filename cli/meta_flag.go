package cli

import (
	"fmt"
	"strings"

	"github.com/second-moment-ai/shmem/internal/types"
)

const metaFlagHelp = "Only consider facts whose metadata has KEY=VALUE (repeatable; the same key repeated matches any of its values, different keys must all match)"

// parseMetaFlags turns repeated --meta KEY=VALUE flags into a filter. A key
// given more than once matches any of its values.
func parseMetaFlags(flags []string) (types.MetaFilter, error) {
	if len(flags) == 0 {
		return nil, nil
	}
	m := types.MetaFilter{}
	for _, f := range flags {
		k, v, ok := strings.Cut(f, "=")
		if !ok {
			return nil, fmt.Errorf("--meta %q: want KEY=VALUE", f)
		}
		m[k] = append(m[k], v)
	}
	if err := m.Validate(); err != nil {
		return nil, err
	}
	return m, nil
}
