package types

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// The registry guard.
//
// TestMetaKeysRegistered parses every non-test Go file in the module,
// collects the string keys shmem's own code uses in fact metadata, and
// fails listing each key that is neither in the registry (metakeys.go)
// nor in descriptiveMetaKeys below. The point is that a new key shmem
// writes for itself cannot land without someone deciding its class: a
// key shmem acts on or vouches for goes in the registry, where callers
// cannot set or forge it; a key shmem writes only to describe a fact
// (an importer's source_file) goes in the
// descriptive list, and stays the caller's to set too.
//
// It does the same for values of a reserved-value key (kind): every
// constant shmem's code compares such a key with or sets it to must be
// one of the key's reserved values in the registry (kind=read,
// kind=share-event) or be listed in freeMetaValues below. Otherwise a
// branch such as f.Metadata["kind"] == "nomination" would act on a value
// any caller can set through add_memory.
//
// It reads syntax only (go/parser and go/ast, no type checker), so it
// is a heuristic. It counts as fact metadata:
//
//   - a selector X.F where F is the name of a struct field that holds
//     metadata somewhere in the module: Metadata, any field of type
//     types.MetaFilter (store's Meta and Exclude filters, mcpserver's
//     RequestScope.Meta), and a metadata map field named as a variable
//     below (ClientMeta). Fields are matched by name alone, so a field of
//     another type that shares such a name is taken for metadata too;
//   - a variable named meta, metadata or md, or ending in Meta or
//     Metadata (baseMeta, clientMeta), unless it is declared in the same
//     function with a type that is not a metadata map;
//   - a variable, parameter, result or map literal that metadata flows
//     to or from: by assignment, as such a field's value, as the
//     argument of a parameter found to be metadata, as the value of a
//     return found to be metadata, or through a copy (maps.Copy, or a
//     loop for k, v := range src { dst[k] = v }). Flow through a call
//     goes only to the module's own functions, and only to parameters
//     and results with a metadata map type (string to string, to a list
//     of strings, or to raw JSON, or types.MetaFilter). Functions are
//     matched by name and argument count, not by package, so two
//     functions that share both share their answer.
//
// A metadata map's keys are the constant keys of its index expressions
// (meta["k"], f.Metadata[types.MetaKind]), of delete calls on it, and of
// its map literals; constants are resolved across the module's
// packages, and so are + concatenations of them and string(...)
// conversions. It also takes as keys:
//
//   - every string constant in this package named Meta*, Stamp* or *Key;
//   - the keys of a package-level key table: a map literal keyed by
//     string, of any value type, in a package-level variable named as
//     above or ending in Keys (qa's structuralMeta, cli's
//     snapshotLocalKeys), the sets in which shmem's code decides what to
//     do with a key;
//   - keys shmem's SQL reads: the key argument of types.MetaKeyExpr, and
//     a JSON path into a column named metadata (json_extract(f.metadata,
//     '$.kind')), written in one string literal or concatenated from a
//     constant ('$.` + ViaKey + `').
//
// A key's values are the constants it is compared with (== or !=) or
// switched on as meta["k"], assigned to it, or given it in a metadata
// map literal (a filter's list of values counts each), and, in SQL, the
// value json_extract of a metadata path is compared with or json_set
// gives it, in one literal or concatenated as for keys, and the value a
// types.MetaKeyExpr is compared with.
//
// What it misses: keys computed at run time (meta[k] in a loop, a key
// built with fmt.Sprintf, a JSON path filled in by a format string as
// in store's messageMeta), keys handed to a helper that takes the key
// as a string parameter (metaValue(f, "kind")), metadata held in a
// variable with an unrelated name that no flow above reaches, key
// tables of another shape (readfact.OldKeys, a slice of pairs) or name,
// a JSON path whose column is not plainly a metadata column
// (json_remove over a patched value in store's readkind.go), and keys
// written by code outside this module (skills, scripts, other repos).
// For values it misses, beyond the keys it misses: a value compared
// after the key's value has been copied to a variable (kind :=
// f.Metadata["kind"]; kind == "x") or scanned out of SQL into one (as
// store's ranking reads kind), a value passed to a helper, a value in a
// strings function (strings.HasPrefix(meta["kind"], "x")), SQL written
// with json_object or bind arguments (kind = ? with the value in Go),
// and the values of keys other than reserved-value keys, which it does
// not check: a key shmem acts on by value is the registry's to reserve
// whole. It also cannot tell a metadata map from another map[string]string that
// a shared helper passes along, so a key may be reported that is not
// fact metadata; such a key belongs in neither list, and the fix is to
// rename the variable or helper, or to make the flow plainer, not to
// list it.

// descriptiveMetaKeys are keys shmem's own code writes or reads that it
// neither acts on nor vouches for, each with where it comes from. They
// are free: a caller may set any of them. A key that shmem starts to act
// on (a filter that trusts it, a decision that reads it) moves to the
// registry. The test also fails on an entry nothing in the code uses any
// more, so the list stays a description of the code. An entry ending in
// ".*" covers every key that starts with what comes before the "*".
var descriptiveMetaKeys = map[string]string{
	// Importers (cli/import*.go): where an imported fact came from, in
	// the source tool's own terms.
	"imported_from":      "importers: the tool a fact came from; import dedup reads it to tell an import from a live capture",
	"source_file":        "importers: the file a fact was read from",
	"section":            "markdown importer: the headings above a paragraph",
	"seq":                "Muse importer: the message's sequence number in its chat",
	"turn_id":            "Muse importer: the turn a message belongs to in its chat",
	"conversation_id":    "ChatGPT importer: the conversation's id",
	"conversation_title": "ChatGPT importer: the conversation's title",
	"composer_id":        "Cursor importer: the chat's id",
	"composer_name":      "Cursor importer: the chat's name",
	"session_title":      "OpenCode importer: the session's title",
	"task_id":            "Cline importer: the task's id",
	"variant":            "Cline importer: the VS Code extension or the CLI",
	"provider":           "Cline importer: the model provider",
	"model":              "Cline importer: the model",
	"workspace_root":     "Cline importer: the task's workspace",
	"team_name":          "Cline importer: the team",
	"snapshot_id":        "snapshot import: the fact's id in the exporting store; a later import reads it to relink parent_fact_id within the same store",
	"turn_idx":           "a fact's turn in its conversation; QA reads it only to order facts",
	// The agent gateway (internal/gateway): what a recorded request was,
	// as the gateway saw it. Nothing reads these back.
	"gw.*": "agent gateway: the request's source, user, group, trace, provider, model and role, and its other attributes",
	// Carriers of a fact's own fields through code that sees only its
	// metadata: sync's push queue, where the sync layer sets them from
	// the fact and remotedb lifts them out of the metadata it sends
	// (cleanClientMetadata). Snapshot import drops them, as it drops the
	// two below.
	"id":      "sync's push queue: the fact's id, sent as the write's own id",
	"project": "sync's push queue: the fact's project, sent as the write's own project; a shmem add --batch record names its project here",
	// A raw export's copies of a fact's own columns, which snapshot import
	// drops (snapshotLocalKeys) so the importer's store decides them.
	// shmem reads the columns, never these keys.
	"owner_user": "snapshot import: an export's copy of the fact's owner column, dropped on import",
	"remote_id":  "snapshot import: an export's copy of the fact's remote id column, dropped on import",
	// A share event's companion. Every reader checks kind=share-event, a
	// reserved value, first.
	"unsynced_project": "unsync events (internal/sync/deletes.go): the project facts left",
}

// freeMetaValues are values of a reserved-value key (kind) that shmem's
// own code compares the key with or sets it to, and that callers may set
// too, as key=value, each with where it comes from. A value shmem acts
// on (a filter that trusts it, a decision that reads it) is reserved in
// the registry instead. Like descriptiveMetaKeys, an entry nothing uses
// any more fails the test.
var freeMetaValues = map[string]string{}

// descriptiveEntry returns the descriptiveMetaKeys entry covering k, or
// "".
func descriptiveEntry(k string) string {
	if descriptiveMetaKeys[k] != "" {
		return k
	}
	for e := range descriptiveMetaKeys {
		if p, ok := strings.CutSuffix(e, "*"); ok && strings.HasPrefix(k, p) && len(k) > len(p) {
			return e
		}
	}
	return ""
}

func TestMetaKeysRegistered(t *testing.T) {
	root := moduleRoot(t)
	scan, vals, err := scanModuleMeta(root)
	if err != nil {
		t.Fatal(err)
	}

	used := map[string]bool{} // descriptive entries some code uses
	unregistered := map[string][]string{}
	for _, s := range scan {
		if registeredMetaKey(s.Key) {
			continue
		}
		if e := descriptiveEntry(s.Key); e != "" {
			used[e] = true
			continue
		}
		rel, _ := filepath.Rel(root, s.Pos.Filename)
		unregistered[s.Key] = append(unregistered[s.Key], fmt.Sprintf("%s:%d", rel, s.Pos.Line))
	}
	if len(unregistered) > 0 {
		var lines []string
		for k, at := range unregistered {
			sort.Strings(at)
			if len(at) > 3 {
				at = append(at[:3], fmt.Sprintf("and %d more", len(at)-3))
			}
			lines = append(lines, fmt.Sprintf("  %q at %s", k, strings.Join(at, ", ")))
		}
		sort.Strings(lines)
		t.Errorf("metadata keys used by shmem's code but not registered:\n%s\n"+
			"Add each to the registry in internal/types/metakeys.go if shmem acts on "+
			"or vouches for it, or to descriptiveMetaKeys in %s if it only describes "+
			"a fact.", strings.Join(lines, "\n"), "internal/types/metakeys_guard_test.go")
	}

	// A reserved-value key's values: each constant shmem's code compares
	// it with or sets it to is a reserved value, which callers cannot
	// set, or a free value listed in freeMetaValues.
	usedValue := map[string]bool{}
	badValue := map[string][]string{}
	for _, v := range vals {
		if e, ok := LookupMetaKey(v.Key); !ok || e.Class != MetaReservedValue || ReservedMetaValue(v.Key, v.Value) {
			continue
		}
		kv := v.Key + "=" + v.Value
		if freeMetaValues[kv] != "" {
			usedValue[kv] = true
			continue
		}
		rel, _ := filepath.Rel(root, v.Pos.Filename)
		badValue[kv] = append(badValue[kv], fmt.Sprintf("%s:%d", rel, v.Pos.Line))
	}
	if len(badValue) > 0 {
		var lines []string
		for kv, at := range badValue {
			sort.Strings(at)
			lines = append(lines, fmt.Sprintf("  %q at %s", kv, strings.Join(at, ", ")))
		}
		sort.Strings(lines)
		t.Errorf("values of reserved-value keys used by shmem's code but neither reserved nor listed as free:\n%s\n"+
			"Add each to its key's Values in internal/types/metakeys.go if shmem acts on "+
			"or vouches for it, or to freeMetaValues in %s if a caller may set it.",
			strings.Join(lines, "\n"), "internal/types/metakeys_guard_test.go")
	}
	for kv := range freeMetaValues {
		k, v, _ := strings.Cut(kv, "=")
		if ReservedMetaValue(k, v) {
			t.Errorf("free value %q is also reserved in the registry; keep one", kv)
		}
		if !usedValue[kv] {
			t.Errorf("free value %q is not used by any code the guard reads; remove it", kv)
		}
	}

	for k := range descriptiveMetaKeys {
		if registeredMetaKey(strings.TrimSuffix(k, "*")) {
			t.Errorf("descriptive key %q is also in the registry; keep one", k)
		}
		if !used[k] {
			t.Errorf("descriptive key %q is not used by any code the guard reads; remove it", k)
		}
	}
}

// registeredMetaKey reports whether k has a registry entry, counting a
// prefix entry's own key (stamp_, shared.) as registered.
func registeredMetaKey(k string) bool {
	if _, ok := LookupMetaKey(k); ok {
		return true
	}
	for _, e := range metaRegistry {
		if e.Prefix && e.Key == k {
			return true
		}
	}
	return false
}

// The scanner must find metadata keys in each shape it claims to, and
// skip maps that are not metadata. If it stops finding one of these, the
// guard above stops guarding that shape without failing.
func TestMetaKeyScannerShapes(t *testing.T) {
	files := map[string]string{
		"keys/keys.go": `package keys
const MetaThing = "k_const"
const Prefix = "k_"
const MetaConv = "k_conv"
const SQLKey = "k_sql_concat"
const ValCase = "v_case2"
const ValSQL = "v_sql_concat"
const ValSet = "v_sql_set"

type MetaFilter map[string][]string
`,
		"internal/types/types.go": `package types
const MetaDeclared = "k_types_const"
const StampThing = "k_stamp_const"
const ThingKey = "k_key_const"
const SomethingElse = "not_meta_const"

func MetaKeyExpr(col, k string) string { return col + k }
`,
		"a/a.go": `package a

import (
	"encoding/json"
	"maps"

	"example.com/m/internal/types"
	"example.com/m/keys"
)

type Fact struct{ Metadata map[string]string }

const localKey = "k_local"

func reads(f Fact) string { return f.Metadata["k_selector"] + f.Metadata[keys.MetaThing] }

func writes() Fact {
	meta := map[string]string{"k_literal": "v"}
	meta["k_index"] = "v"
	meta[localKey] = "v"
	meta[keys.Prefix+"concat"] = "v"
	delete(meta, "k_delete")
	return Fact{Metadata: meta}
}

func field() Fact { return Fact{Metadata: map[string]string{"k_field": "v"}} }

func viaParam(extra map[string]string) Fact {
	extra["k_param"] = "v"
	return Fact{Metadata: extra}
}

func caller() Fact {
	x := map[string]string{"k_arg": "v"}
	return viaParam(x)
}

func built() map[string]string { return map[string]string{"k_result": "v"} }

func useBuilt() Fact { return Fact{Metadata: built()} }

func alias(f Fact) {
	m := f.Metadata
	m["k_alias"] = "v"
}

func copyLoop(f Fact, extra map[string]string) {
	for k, v := range extra {
		f.Metadata[k] = v
	}
}

func callsCopy(f Fact) { copyLoop(f, map[string]string{"k_copy_loop": "v"}) }

func mapsCopy(f Fact) {
	src := map[string]string{"k_maps_copy": "v"}
	maps.Copy(f.Metadata, src)
}

func notMetadata(data []byte) {
	env := map[string]string{"NOT_META": "v"}
	env["NOT_META_EITHER"] = "v"
	var meta map[string]any
	_ = json.Unmarshal(data, &meta)
	_ = meta["not_meta_any"]
	_ = env
}

func marshals(f Fact) {
	_, _ = json.Marshal(f.Metadata)
	_, _ = json.Marshal(map[string]string{"not_meta_marshal": "v"})
}

// Metadata by its variable's name alone: it never reaches a Metadata
// field.
func nameOnly() {
	meta := map[string]string{}
	meta["k_name"] = "v"
	_ = meta
}

type opts struct{ Exclude keys.MetaFilter }

func filter() opts { return opts{Exclude: keys.MetaFilter{"k_filter": nil}} }

func varSpec() Fact {
	var x = map[string]string{"k_var": "v"}
	return Fact{Metadata: x}
}

func two() (int, map[string]string) { return 0, map[string]string{"k_multi": "v"} }

func multi() Fact {
	_, m := two()
	return Fact{Metadata: m}
}

func funcLit() Fact {
	build := func(x map[string]string) Fact { return Fact{Metadata: x} }
	return build(map[string]string{"k_funclit": "v"})
}

func conv(f Fact) string { return f.Metadata[string(keys.MetaConv)] }

var structuralMeta = map[string]bool{"k_table": true}

var localKeys = map[string]bool{"k_keys_table": true}

var colors = map[string]bool{"not_meta_table": true}

const sqlPath = "SELECT json_extract(f.metadata, '$.k_sql_path') FROM facts"

const sqlConcat = "json_extract(CASE WHEN json_valid(metadata) THEN metadata END, '$." + keys.SQLKey + "')"

const otherJSON = "json_extract(p.data, '$.not_meta_path')"

func sqlExpr() string { return types.MetaKeyExpr("metadata", "k_key_expr") }

// A filter held in a struct field named other than Metadata: the field
// is metadata because its type is a filter, or a metadata map under a
// metadata name.
type listIn struct {
	Meta       keys.MetaFilter
	Exclude    keys.MetaFilter
	ClientMeta map[string]string
	Labels     map[string]string
}

func filterFields(in listIn) bool {
	_, ok := in.Meta["k_filter_field"]
	return ok || in.Exclude["k_exclude_field"] != nil || in.ClientMeta["k_named_field"] != ""
}

func filterFieldAlias(in listIn) int {
	m := in.Meta
	return len(m["k_filter_alias"])
}

func filterFieldValue() listIn {
	x := map[string][]string{"k_filter_kv": nil}
	return listIn{Exclude: x}
}

func labels(in listIn) string { return in.Labels["not_meta_field"] }

// Values: the constants a metadata key is compared with or set to.
const valNeq = "v_neq"

func values(f Fact) bool {
	meta := map[string]string{"k_val_lit": "v_lit"}
	meta["k_val_set"] = "v_set"
	switch f.Metadata["k_val_switch"] {
	case "v_case1", keys.ValCase:
	}
	return f.Metadata["k_val_eq"] == "v_eq" || valNeq != f.Metadata[keys.MetaThing] || meta["k_val_empty"] == ""
}

func filterValue() opts { return opts{Exclude: keys.MetaFilter{"k_val_filter": {"v_filter"}}} }

func notValue(env map[string]string, f Fact) bool {
	return env["NOT_META"] == "not_value" || f.Metadata["k_val_eq"] < "not_value_lt"
}

const sqlValue = "SELECT 1 FROM facts f WHERE json_extract(metadata, '$.k_sqlv') = 'v_sql_in' AND " +
	"IFNULL(CASE WHEN json_valid(f.metadata) THEN json_extract(f.metadata, '$.k_sqlv2') END, '') != 'v_sql_case' AND " +
	"json_type(metadata, '$.k_sqlv') = 'not_value_type'"

const sqlValueConcat = "json_extract(metadata, '$." + keys.SQLKey + "') = '" + keys.ValSQL + "'"

const sqlValueSet = "json_set(metadata, '$." + keys.SQLKey + "', '" + keys.ValSet + "')"

func sqlValueExpr() string { return types.MetaKeyExpr("metadata", "k_key_expr") + " = 'v_key_expr'" }
`,
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/m\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for name, src := range files {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	sites, vals, err := scanModuleMeta(dir)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, s := range sites {
		got[s.Key] = true
	}
	gotVal := map[string]bool{}
	for _, v := range vals {
		gotVal[v.Key+"="+v.Value] = true
	}
	for _, kv := range []string{
		"k_val_lit=v_lit", "k_val_set=v_set", "k_val_switch=v_case1", "k_val_switch=v_case2",
		"k_val_eq=v_eq", "k_const=v_neq", "k_val_filter=v_filter",
		"k_sqlv=v_sql_in", "k_sqlv2=v_sql_case", "k_sql_concat=v_sql_concat",
		"k_sql_concat=v_sql_set", "k_key_expr=v_key_expr",
	} {
		if !gotVal[kv] {
			t.Errorf("scanner missed the value %q", kv)
		}
	}
	for kv := range gotVal {
		if strings.Contains(kv, "not_value") || strings.HasSuffix(kv, "=") {
			t.Errorf("scanner took %q for a metadata value", kv)
		}
	}
	for _, k := range []string{
		"k_selector", "k_const", "k_literal", "k_index", "k_local", "k_concat",
		"k_delete", "k_field", "k_param", "k_arg", "k_result", "k_alias",
		"k_copy_loop", "k_maps_copy", "k_types_const",
		"k_name", "k_filter", "k_var", "k_multi", "k_funclit", "k_conv",
		"k_stamp_const", "k_key_const", "k_table", "k_keys_table",
		"k_sql_path", "k_sql_concat", "k_key_expr",
		"k_filter_field", "k_exclude_field", "k_named_field", "k_filter_alias", "k_filter_kv",
	} {
		if !got[k] {
			t.Errorf("scanner missed %q", k)
		}
	}
	for _, k := range []string{
		"NOT_META", "NOT_META_EITHER", "not_meta_any", "not_meta_marshal",
		"not_meta_const", "k_", "not_meta_table", "not_meta_path", "not_meta_field",
	} {
		if got[k] {
			t.Errorf("scanner took %q for a metadata key", k)
		}
	}
}

// moduleRoot returns the directory of the go.mod above the test.
func moduleRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("no go.mod above the test")
		}
		dir = parent
	}
}

// metaKeySite is one use of a constant metadata key.
type metaKeySite struct {
	Key string
	Pos token.Position
}

// metaValueSite is one constant value a constant metadata key is
// compared with or set to.
type metaValueSite struct {
	Key, Value string
	Pos        token.Position
}

// metaName matches variable names taken for fact metadata.
var metaName = regexp.MustCompile(`^(meta|metadata|md)$|[a-z0-9](Meta|Metadata)$`)

// typesPkgKeyConst matches this package's constants that name metadata
// keys.
var typesPkgKeyConst = regexp.MustCompile(`^(Meta|Stamp)[A-Z]|Key$`)

type scanFile struct {
	pkg     string // import path
	file    *ast.File
	imports map[string]string // local name -> import path
}

type constDef struct {
	f    *scanFile
	expr ast.Expr
}

// funcScope is one top-level function and the literals inside it, which
// share its variable names.
type funcScope struct {
	f     *scanFile
	decl  *ast.FuncDecl
	meta  map[string]bool       // variables found to be metadata
	decls map[string][]ast.Expr // the types variables are declared with
}

type metaScanner struct {
	fset    *token.FileSet
	consts  map[string]constDef // import path + "." + name
	files   []*scanFile
	funcs   []*funcScope
	litKey  map[*ast.FuncLit]string
	params  map[string]map[int]bool // callee key -> parameter index
	results map[string]map[int]bool // callee key -> result index
	// mapParams and mapResults are the module's functions' parameters
	// and results that have a metadata map type. Flow goes only through
	// those, so a call to json.Marshal or a function taking any does not
	// carry metadata to every other call of it.
	mapParams  map[string]map[int]bool
	mapResults map[string]map[int]bool
	metaLits   map[*ast.CompositeLit]bool
	changed    bool
	// tables are package-level map literals named as key tables
	// (structuralMeta, snapshotLocalKeys): the sets in which shmem's code
	// decides what to do with a key.
	tables []tableLit
	values []metaValueSite
	// fields are the names of the module's struct fields that hold
	// metadata: Metadata, any field of filter type (store's Meta and
	// Exclude), and a metadata map under a metadata name (ClientMeta).
	fields map[string]bool
}

// tableLit is a package-level key table and the file it is in.
type tableLit struct {
	f   *scanFile
	lit *ast.CompositeLit
}

// scanModuleMeta returns every constant metadata key the non-test Go
// files of the module rooted at root use, and every constant value they
// compare such a key with or set it to.
func scanModuleMeta(root string) ([]metaKeySite, []metaValueSite, error) {
	modBytes, err := os.ReadFile(filepath.Join(root, "go.mod"))
	if err != nil {
		return nil, nil, err
	}
	var mod string
	for _, line := range strings.Split(string(modBytes), "\n") {
		if strings.HasPrefix(line, "module ") {
			mod = strings.TrimSpace(strings.TrimPrefix(line, "module "))
			break
		}
	}
	if mod == "" {
		return nil, nil, fmt.Errorf("no module line in %s/go.mod", root)
	}

	s := &metaScanner{
		fset:     token.NewFileSet(),
		consts:   map[string]constDef{},
		litKey:   map[*ast.FuncLit]string{},
		params:   map[string]map[int]bool{},
		results:  map[string]map[int]bool{},
		metaLits: map[*ast.CompositeLit]bool{},

		mapParams:  map[string]map[int]bool{},
		mapResults: map[string]map[int]bool{},
		fields:     map[string]bool{"Metadata": true},
	}
	pkgName := map[string]string{}
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name := d.Name()
		if d.IsDir() {
			if path != root && (name == "testdata" || name == "vendor" || name == "node_modules" ||
				strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_")) {
				return filepath.SkipDir
			}
			if path != root {
				if _, err := os.Stat(filepath.Join(path, "go.mod")); err == nil {
					return filepath.SkipDir // another module
				}
			}
			return nil
		}
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			return nil
		}
		f, err := parser.ParseFile(s.fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, filepath.Dir(path))
		pkg := mod
		if rel != "." {
			pkg = mod + "/" + filepath.ToSlash(rel)
		}
		pkgName[pkg] = f.Name.Name
		s.files = append(s.files, &scanFile{pkg: pkg, file: f})
		return nil
	})
	if err != nil {
		return nil, nil, err
	}

	for _, sf := range s.files {
		sf.imports = map[string]string{}
		for _, im := range sf.file.Imports {
			p, _ := strconv.Unquote(im.Path.Value)
			local := p[strings.LastIndex(p, "/")+1:]
			if n, ok := pkgName[p]; ok {
				local = n
			}
			if im.Name != nil {
				local = im.Name.Name
			}
			sf.imports[local] = p
		}
		ast.Inspect(sf.file, func(n ast.Node) bool {
			if st, ok := n.(*ast.StructType); ok {
				for _, f := range st.Fields.List {
					for _, id := range f.Names {
						if isMetaFilterType(f.Type) || (isMapType(f.Type) && metaName.MatchString(id.Name)) {
							s.fields[id.Name] = true
						}
					}
				}
			}
			return true
		})
		for _, d := range sf.file.Decls {
			switch d := d.(type) {
			case *ast.GenDecl:
				if d.Tok == token.VAR {
					s.collectTables(sf, d)
					continue
				}
				if d.Tok != token.CONST {
					continue
				}
				for _, sp := range d.Specs {
					vs := sp.(*ast.ValueSpec)
					for i, n := range vs.Names {
						if i < len(vs.Values) {
							s.consts[sf.pkg+"."+n.Name] = constDef{sf, vs.Values[i]}
						}
					}
				}
			case *ast.FuncDecl:
				if d.Body != nil {
					s.funcs = append(s.funcs, s.newScope(sf, d))
				}
			}
		}
	}

	// Propagate until nothing new is found to be metadata.
	for range 50 {
		s.changed = false
		for _, fn := range s.funcs {
			s.flow(fn)
		}
		if !s.changed {
			break
		}
	}

	var sites []metaKeySite
	add := func(sf *scanFile, e ast.Expr) {
		if k, ok := s.resolve(sf, e, 0); ok {
			sites = append(sites, metaKeySite{Key: k, Pos: s.fset.Position(e.Pos())})
		}
	}
	for _, fn := range s.funcs {
		ast.Inspect(fn.decl.Body, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.IndexExpr:
				if s.isMeta(fn, n.X) {
					add(fn.f, n.Index)
				}
			case *ast.CallExpr:
				if id, ok := n.Fun.(*ast.Ident); ok && id.Name == "delete" && len(n.Args) == 2 && s.isMeta(fn, n.Args[0]) {
					add(fn.f, n.Args[1])
				}
			case *ast.CompositeLit:
				if (s.metaLits[n] && isMapType(n.Type)) || isMetaFilterType(n.Type) {
					for _, el := range n.Elts {
						if kv, ok := el.(*ast.KeyValueExpr); ok {
							add(fn.f, kv.Key)
							s.litValues(fn.f, kv)
						}
					}
				}
			case *ast.BinaryExpr:
				if n.Op == token.EQL || n.Op == token.NEQ {
					s.indexValue(fn, n.X, n.Y)
					s.indexValue(fn, n.Y, n.X)
				}
			case *ast.AssignStmt:
				if len(n.Lhs) == len(n.Rhs) {
					for i := range n.Lhs {
						s.indexValue(fn, n.Lhs[i], n.Rhs[i])
					}
				}
			case *ast.SwitchStmt:
				if n.Tag != nil {
					for _, st := range n.Body.List {
						for _, e := range st.(*ast.CaseClause).List {
							s.indexValue(fn, n.Tag, e)
						}
					}
				}
			}
			return true
		})
	}
	for _, t := range s.tables {
		for _, el := range t.lit.Elts {
			if kv, ok := el.(*ast.KeyValueExpr); ok {
				add(t.f, kv.Key)
			}
		}
	}
	for _, sf := range s.files {
		s.sqlKeys(sf, add)
	}
	typesPkg := mod + "/internal/types"
	for key, c := range s.consts {
		if c.f.pkg != typesPkg {
			continue
		}
		name := strings.TrimPrefix(key, typesPkg+".")
		if !typesPkgKeyConst.MatchString(name) {
			continue
		}
		if v, ok := s.resolve(c.f, c.expr, 0); ok {
			sites = append(sites, metaKeySite{Key: v, Pos: s.fset.Position(c.expr.Pos())})
		}
	}
	return sites, s.values, nil
}

// value records that key k (an expression in sf) is compared with or set
// to v, if both are constants and v is not empty.
func (s *metaScanner) value(sf *scanFile, k, v ast.Expr) {
	key, ok := s.resolve(sf, k, 0)
	if !ok {
		return
	}
	val, ok := s.resolve(sf, v, 0)
	if !ok || val == "" {
		return
	}
	s.values = append(s.values, metaValueSite{Key: key, Value: val, Pos: s.fset.Position(v.Pos())})
}

// indexValue records the value of other where side is a metadata index
// expression (f.Metadata["kind"]) in fn.
func (s *metaScanner) indexValue(fn *funcScope, side, other ast.Expr) {
	ix, ok := ast.Unparen(side).(*ast.IndexExpr)
	if !ok || !s.isMeta(fn, ix.X) {
		return
	}
	s.value(fn.f, ix.Index, other)
}

// litValues records the value of one entry of a metadata map literal: a
// constant, or a filter's list of constants.
func (s *metaScanner) litValues(sf *scanFile, kv *ast.KeyValueExpr) {
	if list, ok := ast.Unparen(kv.Value).(*ast.CompositeLit); ok {
		for _, e := range list.Elts {
			s.value(sf, kv.Key, e)
		}
		return
	}
	s.value(sf, kv.Key, kv.Value)
}

// tableName matches the names of package-level key tables.
var tableName = regexp.MustCompile(`^(meta|metadata|md)$|[a-z0-9](Meta|Metadata|Keys)$`)

// collectTables records the package-level map literals of a var
// declaration that are key tables: a map keyed by string, with any value
// type, held in a variable whose name says it is one.
func (s *metaScanner) collectTables(sf *scanFile, d *ast.GenDecl) {
	for _, sp := range d.Specs {
		vs := sp.(*ast.ValueSpec)
		for i, n := range vs.Names {
			if i >= len(vs.Values) || !tableName.MatchString(n.Name) {
				continue
			}
			lit, ok := ast.Unparen(vs.Values[i]).(*ast.CompositeLit)
			if !ok {
				continue
			}
			if m, ok := lit.Type.(*ast.MapType); ok && isIdent(m.Key, "string") {
				s.tables = append(s.tables, tableLit{sf, lit})
			}
		}
	}
}

// sqlPathIn matches a JSON path into a metadata column inside one string
// literal: json_extract(f.metadata, '$.kind'). sqlPathEnd matches a
// literal that ends where a concatenated key begins:
// json_extract(metadata, '$.` + ViaKey + `').
var (
	sqlPathIn  = regexp.MustCompile(`metadata(?:\s+END)?\s*,\s*'\$\.([A-Za-z_][A-Za-z0-9_]*)'`)
	sqlPathEnd = regexp.MustCompile(`metadata(?:\s+END)?\s*,\s*'\$\.$`)
)

// The values SQL compares a metadata key with or sets it to.
// sqlValueIn matches json_extract(metadata, '$.kind') = 'share-event'
// (or != , with the path inside CASE WHEN json_valid(...) and IFNULL),
// and json_set(metadata, '$.kind', 'read'), in one string literal.
// sqlValuePathEnd matches a literal that ends where a concatenated key
// begins, as sqlPathEnd does but only in json_extract or json_set; the
// literal after the key must then match sqlValueAfterPath, and after a
// types.MetaKeyExpr call sqlValueAfterExpr. In both, group 1 is a value
// written out; a literal that ends at the opening quote takes the value
// from the operand that follows it.
var (
	sqlValueIn = regexp.MustCompile(`json_(?:extract|set)\((?:CASE WHEN json_valid\([\w.]+\) THEN )?[\w.]*metadata(?:\s+END)?\s*,\s*'\$\.([A-Za-z_][A-Za-z0-9_]*)'` +
		`(?:\)(?:\s*END)?(?:\s*,\s*''\))?\s*(?:=|!=)|\s*,)\s*'([^']*)'`)
	sqlValuePathEnd   = regexp.MustCompile(`json_(?:extract|set)\((?:CASE WHEN json_valid\([\w.]+\) THEN )?[\w.]*metadata(?:\s+END)?\s*,\s*'\$\.$`)
	sqlValueAfterPath = regexp.MustCompile(`^'(?:\)(?:\s*END)?(?:\s*,\s*''\))?\s*(?:=|!=)|\s*,)\s*'(?:([^']*)'|$)`)
	sqlValueAfterExpr = regexp.MustCompile(`^(?:\s*,\s*''\))?\s*(?:=|!=)\s*'(?:([^']*)'|$)`)
)

// sqlValue records the value a literal after a key in SQL gives it: the
// one written out in the literal (m, from sqlValueAfterPath or
// sqlValueAfterExpr), or else next, the operand after the literal.
func (s *metaScanner) sqlValue(sf *scanFile, key ast.Expr, lit *ast.BasicLit, m []int, next ast.Expr) {
	if m == nil {
		return
	}
	if m[2] >= 0 {
		v, _ := stringLit(lit)
		s.value(sf, key, &ast.BasicLit{ValuePos: lit.Pos(), Kind: token.STRING, Value: strconv.Quote(v[m[2]:m[3]])})
		return
	}
	if next != nil {
		s.value(sf, key, next)
	}
}

// sqlKeys passes add the metadata keys sf names in SQL: the key argument
// of types.MetaKeyExpr calls, and the keys of JSON paths into a metadata
// column, written out or concatenated from constants.
func (s *metaScanner) sqlKeys(sf *scanFile, add func(*scanFile, ast.Expr)) {
	inChain := map[*ast.BinaryExpr]bool{}
	ast.Inspect(sf.file, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.CallExpr:
			if calleeName(n) == "MetaKeyExpr" && len(n.Args) == 2 {
				add(sf, n.Args[1])
			}
		case *ast.BasicLit:
			if v, ok := stringLit(n); ok {
				for _, m := range sqlPathIn.FindAllStringSubmatch(v, -1) {
					add(sf, &ast.BasicLit{ValuePos: n.Pos(), Kind: token.STRING, Value: strconv.Quote(m[1])})
				}
				for _, m := range sqlValueIn.FindAllStringSubmatch(v, -1) {
					s.value(sf, &ast.BasicLit{ValuePos: n.Pos(), Kind: token.STRING, Value: strconv.Quote(m[1])},
						&ast.BasicLit{ValuePos: n.Pos(), Kind: token.STRING, Value: strconv.Quote(m[2])})
				}
			}
		case *ast.BinaryExpr:
			if n.Op != token.ADD || inChain[n] {
				return true
			}
			var ops []ast.Expr
			var flatten func(e ast.Expr)
			flatten = func(e ast.Expr) {
				if b, ok := ast.Unparen(e).(*ast.BinaryExpr); ok && b.Op == token.ADD {
					inChain[b] = true
					flatten(b.X)
					flatten(b.Y)
					return
				}
				ops = append(ops, e)
			}
			flatten(n)
			at := func(i int) (*ast.BasicLit, string) {
				if i < 0 || i >= len(ops) {
					return nil, ""
				}
				lit, ok := ast.Unparen(ops[i]).(*ast.BasicLit)
				if !ok {
					return nil, ""
				}
				v, ok := stringLit(lit)
				if !ok {
					return nil, ""
				}
				return lit, v
			}
			for i := 0; i+1 < len(ops); i++ {
				var next ast.Expr
				if i+3 < len(ops) {
					next = ops[i+3]
				}
				if lit, v := at(i); lit != nil && sqlPathEnd.MatchString(v) {
					add(sf, ops[i+1])
					if sqlValuePathEnd.MatchString(v) {
						if after, av := at(i + 2); after != nil {
							s.sqlValue(sf, ops[i+1], after, sqlValueAfterPath.FindStringSubmatchIndex(av), next)
						}
					}
				}
				if c, ok := ast.Unparen(ops[i]).(*ast.CallExpr); ok && len(c.Args) == 2 && calleeName(c) == "MetaKeyExpr" {
					if i+2 < len(ops) {
						next = ops[i+2]
					} else {
						next = nil
					}
					if after, av := at(i + 1); after != nil {
						s.sqlValue(sf, c.Args[1], after, sqlValueAfterExpr.FindStringSubmatchIndex(av), next)
					}
				}
			}
		}
		return true
	})
}

// calleeName returns the name of the function a call calls, or "".
func calleeName(c *ast.CallExpr) string {
	switch f := c.Fun.(type) {
	case *ast.Ident:
		return f.Name
	case *ast.SelectorExpr:
		return f.Sel.Name
	}
	return ""
}

// stringLit returns the value of a string literal.
func stringLit(l *ast.BasicLit) (string, bool) {
	if l.Kind != token.STRING {
		return "", false
	}
	v, err := strconv.Unquote(l.Value)
	return v, err == nil
}

func (s *metaScanner) newScope(sf *scanFile, d *ast.FuncDecl) *funcScope {
	fn := &funcScope{f: sf, decl: d, meta: map[string]bool{}, decls: map[string][]ast.Expr{}}
	declare := func(id *ast.Ident, t ast.Expr) {
		if id != nil && id.Name != "_" && t != nil {
			fn.decls[id.Name] = append(fn.decls[id.Name], t)
		}
	}
	fields := func(fl *ast.FieldList) {
		if fl == nil {
			return
		}
		for _, f := range fl.List {
			for _, n := range f.Names {
				declare(n, f.Type)
			}
		}
	}
	fields(d.Type.Params)
	fields(d.Type.Results)
	s.signature(funcKey(d.Name.Name, d.Type.Params), d.Type)
	ast.Inspect(d.Body, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.FuncLit:
			fields(n.Type.Params)
			fields(n.Type.Results)
			s.signature(s.litKey[n], n.Type)
		case *ast.ValueSpec:
			for _, id := range n.Names {
				declare(id, n.Type)
			}
		case *ast.AssignStmt:
			if len(n.Lhs) != len(n.Rhs) {
				return true
			}
			for i, l := range n.Lhs {
				id, ok := l.(*ast.Ident)
				if !ok {
					continue
				}
				if lit, ok := n.Rhs[i].(*ast.FuncLit); ok {
					s.litKey[lit] = funcKey(id.Name, lit.Type.Params)
				}
				if n.Tok == token.DEFINE {
					declare(id, exprType(n.Rhs[i]))
				}
			}
		}
		return true
	})
	return fn
}

// signature records which of the parameters and results of the function
// named key have a metadata map type.
func (s *metaScanner) signature(key string, ft *ast.FuncType) {
	if key == "" {
		return
	}
	note := func(m map[string]map[int]bool, fl *ast.FieldList) {
		if fl == nil {
			return
		}
		i := 0
		for _, f := range fl.List {
			n := max(len(f.Names), 1)
			for range n {
				if isMapType(f.Type) {
					if m[key] == nil {
						m[key] = map[int]bool{}
					}
					m[key][i] = true
				}
				i++
			}
		}
	}
	note(s.mapParams, ft.Params)
	note(s.mapResults, ft.Results)
}

// exprType returns the type an expression plainly has, or nil.
func exprType(e ast.Expr) ast.Expr {
	switch e := ast.Unparen(e).(type) {
	case *ast.CompositeLit:
		return e.Type
	case *ast.UnaryExpr:
		if lit, ok := e.X.(*ast.CompositeLit); ok && e.Op == token.AND {
			return &ast.StarExpr{X: lit.Type}
		}
	case *ast.BasicLit:
		return ast.NewIdent(strings.ToLower(e.Kind.String()))
	case *ast.CallExpr:
		if id, ok := e.Fun.(*ast.Ident); ok && (id.Name == "make" || id.Name == "new") && len(e.Args) > 0 {
			return e.Args[0]
		}
	case *ast.FuncLit:
		return e.Type
	}
	return nil
}

// isMapType reports whether t is a map type a fact's metadata can have:
// a map from string to string, to a list of strings (a filter), or to
// raw JSON (a snapshot), or a types.MetaFilter.
func isMapType(t ast.Expr) bool {
	if isMetaFilterType(t) {
		return true
	}
	m, ok := t.(*ast.MapType)
	if !ok || !isIdent(m.Key, "string") {
		return false
	}
	switch v := m.Value.(type) {
	case *ast.Ident:
		return v.Name == "string"
	case *ast.ArrayType:
		return v.Len == nil && isIdent(v.Elt, "string")
	case *ast.SelectorExpr:
		return v.Sel.Name == "RawMessage"
	}
	return false
}

func isMetaFilterType(t ast.Expr) bool {
	switch t := t.(type) {
	case *ast.Ident:
		return t.Name == "MetaFilter"
	case *ast.SelectorExpr:
		return t.Sel.Name == "MetaFilter"
	}
	return false
}

func isIdent(e ast.Expr, name string) bool {
	id, ok := e.(*ast.Ident)
	return ok && id.Name == name
}

// typeOK reports whether a variable may hold metadata: it has no type
// declaration the scanner can see, or one that is a metadata map.
func (fn *funcScope) typeOK(name string) bool {
	ts := fn.decls[name]
	if len(ts) == 0 {
		return true
	}
	for _, t := range ts {
		if isMapType(t) {
			return true
		}
	}
	return false
}

// funcKey names a function by name and parameter count.
func funcKey(name string, params *ast.FieldList) string {
	n := 0
	if params != nil {
		for _, f := range params.List {
			if len(f.Names) == 0 {
				n++
			}
			n += len(f.Names)
		}
	}
	return name + "/" + strconv.Itoa(n)
}

// calleeKey names a call's function as funcKey does, or "".
func calleeKey(c *ast.CallExpr) string {
	fun := ast.Unparen(c.Fun)
	if ix, ok := fun.(*ast.IndexExpr); ok { // generic instantiation
		fun = ix.X
	}
	var name string
	switch f := fun.(type) {
	case *ast.Ident:
		name = f.Name
	case *ast.SelectorExpr:
		name = f.Sel.Name
	default:
		return ""
	}
	switch name {
	case "len", "cap", "delete", "append", "make", "new", "copy", "clear", "panic", "print", "println":
		return ""
	}
	return name + "/" + strconv.Itoa(len(c.Args))
}

// set records parameter or result i of the functions named k as
// metadata, if one of the module's functions so named has a metadata
// map there (allowed).
func (s *metaScanner) set(m, allowed map[string]map[int]bool, k string, i int) {
	if k == "" || m[k][i] || !allowed[k][i] {
		return
	}
	if m[k] == nil {
		m[k] = map[int]bool{}
	}
	m[k][i] = true
	s.changed = true
}

// isMeta reports whether e is metadata in fn.
func (s *metaScanner) isMeta(fn *funcScope, e ast.Expr) bool {
	switch e := ast.Unparen(e).(type) {
	case *ast.Ident:
		return fn.meta[e.Name] || (metaName.MatchString(e.Name) && fn.typeOK(e.Name))
	case *ast.SelectorExpr:
		return s.fields[e.Sel.Name]
	case *ast.CallExpr:
		return s.results[calleeKey(e)][0]
	case *ast.CompositeLit:
		return (s.metaLits[e] && isMapType(e.Type)) || isMetaFilterType(e.Type)
	}
	return false
}

// mark records that e, in fn, is metadata.
func (s *metaScanner) mark(fn *funcScope, e ast.Expr) {
	switch e := ast.Unparen(e).(type) {
	case *ast.Ident:
		if e.Name != "_" && e.Name != "nil" && !fn.meta[e.Name] && fn.typeOK(e.Name) {
			fn.meta[e.Name] = true
			s.changed = true
		}
	case *ast.CallExpr:
		s.set(s.results, s.mapResults, calleeKey(e), 0)
	case *ast.CompositeLit:
		if !s.metaLits[e] {
			s.metaLits[e] = true
			s.changed = true
		}
	}
}

// flow runs one pass of the propagation rules over fn.
func (s *metaScanner) flow(fn *funcScope) {
	// A parameter is metadata where any call passes metadata to it, and
	// the reverse.
	key := funcKey(fn.decl.Name.Name, fn.decl.Type.Params)
	s.flowParams(fn, key, fn.decl.Type)
	s.walk(fn, fn.decl.Body, key, fn.decl.Type)
}

func (s *metaScanner) flowParams(fn *funcScope, key string, ft *ast.FuncType) {
	i := 0
	for _, f := range ft.Params.List {
		names := f.Names
		if len(names) == 0 {
			i++
			continue
		}
		for _, n := range names {
			if isMapType(f.Type) {
				if s.params[key][i] {
					s.mark(fn, n)
				}
				if s.isMeta(fn, n) {
					s.set(s.params, s.mapParams, key, i)
				}
			}
			i++
		}
	}
}

func (s *metaScanner) walk(fn *funcScope, body ast.Node, key string, ft *ast.FuncType) {
	var resultTypes []ast.Expr
	if ft != nil && ft.Results != nil {
		for _, f := range ft.Results.List {
			if len(f.Names) == 0 {
				resultTypes = append(resultTypes, f.Type)
			}
			for range f.Names {
				resultTypes = append(resultTypes, f.Type)
			}
		}
	}
	pair := func(l, r ast.Expr) {
		if s.isMeta(fn, l) {
			s.mark(fn, r)
		}
		if s.isMeta(fn, r) {
			s.mark(fn, l)
		}
	}
	ast.Inspect(body, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.FuncLit:
			k := s.litKey[n]
			if k != "" {
				s.flowParams(fn, k, n.Type)
			}
			s.walk(fn, n.Body, k, n.Type)
			return false
		case *ast.AssignStmt:
			if len(n.Lhs) == len(n.Rhs) {
				for i := range n.Lhs {
					pair(n.Lhs[i], n.Rhs[i])
				}
			} else if c, ok := n.Rhs[0].(*ast.CallExpr); ok && len(n.Rhs) == 1 {
				ck := calleeKey(c)
				for i, l := range n.Lhs {
					if s.results[ck][i] {
						s.mark(fn, l)
					}
					if s.isMeta(fn, l) {
						s.set(s.results, s.mapResults, ck, i)
					}
				}
			}
		case *ast.ValueSpec:
			if len(n.Names) == len(n.Values) {
				for i := range n.Names {
					pair(n.Names[i], n.Values[i])
				}
			}
		case *ast.KeyValueExpr:
			if id, ok := n.Key.(*ast.Ident); ok && s.fields[id.Name] {
				s.mark(fn, n.Value)
			}
		case *ast.RangeStmt:
			// A copy loop, for k, v := range src { dst[k] = v }, makes
			// src and dst the same kind of map.
			key, ok := n.Key.(*ast.Ident)
			if !ok {
				return true
			}
			ast.Inspect(n.Body, func(m ast.Node) bool {
				as, ok := m.(*ast.AssignStmt)
				if !ok || len(as.Lhs) != 1 {
					return true
				}
				if ix, ok := as.Lhs[0].(*ast.IndexExpr); ok && isIdent(ix.Index, key.Name) {
					pair(ix.X, n.X)
				}
				return true
			})
		case *ast.CallExpr:
			if sel, ok := n.Fun.(*ast.SelectorExpr); ok && isIdent(sel.X, "maps") && sel.Sel.Name == "Copy" && len(n.Args) == 2 {
				pair(n.Args[0], n.Args[1])
			}
			ck := calleeKey(n)
			if ck == "" {
				return true
			}
			for i, a := range n.Args {
				if s.params[ck][i] {
					s.mark(fn, a)
				}
				if s.isMeta(fn, a) {
					s.set(s.params, s.mapParams, ck, i)
				}
			}
		case *ast.ReturnStmt:
			if key == "" || len(n.Results) != len(resultTypes) {
				return true
			}
			for i, r := range n.Results {
				if !isMapType(resultTypes[i]) {
					continue
				}
				if s.results[key][i] {
					s.mark(fn, r)
				}
				if s.isMeta(fn, r) {
					s.set(s.results, s.mapResults, key, i)
				}
			}
		}
		return true
	})
}

// resolve returns the string constant e is, in sf.
func (s *metaScanner) resolve(sf *scanFile, e ast.Expr, depth int) (string, bool) {
	if depth > 20 {
		return "", false
	}
	switch e := ast.Unparen(e).(type) {
	case *ast.BasicLit:
		if e.Kind != token.STRING {
			return "", false
		}
		v, err := strconv.Unquote(e.Value)
		return v, err == nil
	case *ast.Ident:
		if c, ok := s.consts[sf.pkg+"."+e.Name]; ok {
			return s.resolve(c.f, c.expr, depth+1)
		}
	case *ast.SelectorExpr:
		x, ok := e.X.(*ast.Ident)
		if !ok {
			return "", false
		}
		if p, ok := sf.imports[x.Name]; ok {
			if c, ok := s.consts[p+"."+e.Sel.Name]; ok {
				return s.resolve(c.f, c.expr, depth+1)
			}
		}
	case *ast.BinaryExpr:
		if e.Op != token.ADD {
			return "", false
		}
		l, ok1 := s.resolve(sf, e.X, depth+1)
		r, ok2 := s.resolve(sf, e.Y, depth+1)
		return l + r, ok1 && ok2
	case *ast.CallExpr:
		// A conversion such as string(types.MetaKind).
		if id, ok := e.Fun.(*ast.Ident); ok && id.Name == "string" && len(e.Args) == 1 {
			return s.resolve(sf, e.Args[0], depth+1)
		}
	}
	return "", false
}
