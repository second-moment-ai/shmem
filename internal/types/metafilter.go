package types

import (
	"fmt"
	"sort"
	"strings"
)

// MetaFilter restricts a read to facts whose metadata matches: for every key,
// the fact's value must equal one of the listed values. Keys are ANDed, values
// within a key are ORed. A nil or empty filter matches every fact.
//
// Matching is exact string equality on the stored metadata value, so a fact
// without the key never matches.
type MetaFilter map[string][]string

// IsZero reports whether the filter has no keys.
func (m MetaFilter) IsZero() bool { return len(m) == 0 }

// Validate rejects filters that can't be expressed: an empty key, a key that
// can't be quoted in a SQLite JSON path, or a key with no values.
func (m MetaFilter) Validate() error {
	for k, vs := range m {
		if k == "" {
			return fmt.Errorf("metadata filter: empty key")
		}
		if strings.ContainsAny(k, "\"\\") {
			return fmt.Errorf("metadata filter: key %q may not contain quotes or backslashes", k)
		}
		if len(vs) == 0 {
			return fmt.Errorf("metadata filter: key %q has no values", k)
		}
	}
	return nil
}

// Matches reports whether meta satisfies the filter. A key with no values
// matches nothing; Validate rejects one from a caller, but a reader's
// fence leaves one to stand for a key the reader may not filter on.
func (m MetaFilter) Matches(meta map[string]string) bool {
	for k, vs := range m {
		got, ok := meta[k]
		if !ok {
			return false
		}
		found := false
		for _, v := range vs {
			if v == got {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// SQL returns a WHERE-clause fragment over the JSON column col, with its bind
// arguments, that holds exactly when Matches would. Keys come out sorted so
// the statement text is stable. Call Validate first: the key is placed in a
// quoted JSON path, which a quote or backslash would break.
//
// A key with no values renders as IN (), which SQLite evaluates as false,
// so it matches nothing, as Matches does.
//
// The column is guarded with json_valid: json_extract raises an error on
// malformed JSON (an empty string included), which would fail the whole
// statement, so such rows simply don't match.
//
// The JSON path is written into the statement as a literal rather than
// bound, so the expression can use an index on it (the store indexes the
// "kind" key, which recall's default exclusion of reads reads on every
// query).
func (m MetaFilter) SQL(col string) (string, []any) {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	var args []any
	for _, k := range keys {
		vs := m[k]
		ph := strings.TrimSuffix(strings.Repeat("?,", len(vs)), ",")
		parts = append(parts, fmt.Sprintf("%s IN (%s)", MetaKeyExpr(col, k), ph))
		for _, v := range vs {
			args = append(args, v)
		}
	}
	return strings.Join(parts, " AND "), args
}

// MetaKeyExpr is the SQL expression SQL compares for key k of the JSON
// column col: the key's value, or NULL when col is not valid JSON or has no
// such key. An index on it must use exactly this text. k must pass
// Validate; a single quote in it is escaped here.
func MetaKeyExpr(col, k string) string {
	path := `'$."` + strings.ReplaceAll(k, "'", "''") + `"'`
	return fmt.Sprintf("json_extract(CASE WHEN json_valid(%s) THEN %s END, %s)", col, col, path)
}

// NotSQL returns a WHERE-clause fragment over col, with its bind arguments,
// that holds exactly when Matches would not: the complement of SQL. A fact
// with no such key, or with metadata that is not valid JSON, is not matched
// and so passes. The filter must not be empty (an empty filter matches
// every fact, so its complement is no fact).
func (m MetaFilter) NotSQL(col string) (string, []any) {
	cond, args := m.SQL(col)
	return "NOT IFNULL((" + cond + "), 0)", args
}
