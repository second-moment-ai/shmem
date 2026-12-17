package mcpserver

import (
	"fmt"

	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/types"
)

// ParseMetaFilter turns a tool's metadata argument into a filter. Each value
// is a string (that value) or a list of strings (any of them). A nil or empty
// argument is no filter.
func ParseMetaFilter(raw map[string]any) (types.MetaFilter, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	m := make(types.MetaFilter, len(raw))
	for k, v := range raw {
		switch v := v.(type) {
		case string:
			m[k] = []string{v}
		case []string:
			m[k] = v
		case []any:
			vals := make([]string, 0, len(v))
			for _, e := range v {
				s, ok := e.(string)
				if !ok {
					return nil, fmt.Errorf("metadata filter: values for %q must be strings, got %T", k, e)
				}
				vals = append(vals, s)
			}
			m[k] = vals
		default:
			return nil, fmt.Errorf("metadata filter: value for %q must be a string or a list of strings, got %T", k, v)
		}
	}
	if err := m.Validate(); err != nil {
		return nil, err
	}
	return m, nil
}

// fenceMetaFilter limits a filter from a reader in another account to the
// metadata that reader can see (store.VisibleEntry). A value it can't see
// is dropped from the filter, and a key left with no values matches no
// fact, as if none carried it: whether results come back can't reveal the
// author's private values, or that the author has reads (kind=read).
func fenceMetaFilter(m types.MetaFilter) types.MetaFilter {
	if m.IsZero() {
		return m
	}
	out := make(types.MetaFilter, len(m))
	for k, vs := range m {
		var seen []string
		for _, v := range vs {
			if store.VisibleEntry(k, v) {
				seen = append(seen, v)
			}
		}
		out[k] = seen
	}
	return out
}
