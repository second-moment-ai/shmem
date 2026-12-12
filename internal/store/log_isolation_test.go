package store

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// The log tables (activity_log, retrievals, hook_runs, sessions, and
// log_meta) are local to the machine: sync, sharing, remote and snapshot
// code must never read or ship them. This guard reads those packages'
// source and fails when one names a log table in SQL, copies a database
// wholesale (VACUUM INTO, ATTACH), calls a store method that reads or
// writes the logs directly, or imports the usage packages. Passing the
// hook's usage callback through (store.LogFn, InsertFactWithLog) is
// allowed: it writes the local store, inside the local transaction.
//
// A package or file added to sync or sharing belongs in the lists below.
var logIsolatedPackages = []string{
	"../sync", "../remotedb", "../remotes", "../shareclient", "../shares", "../sharing",
	"../sharestatus", "../pending", "../staging",
}

var logIsolatedCLIFiles = []string{
	"admin_sync_status.go", "ignore_sync.go", "import_snapshot.go", "login_sync.go", "login_upload.go",
	"project_sync.go", "pull.go", "push.go", "remote.go", "share.go", "share_hosted.go", "share_ops.go",
	"status_share.go", "sync_helper.go",
}

var (
	logTableSQL = regexp.MustCompile(`(?i)\b(from|join|into|update|table|on)\s+(activity_log|retrievals|hook_runs|sessions|log_meta)\b`)
	wholeDBSQL  = regexp.MustCompile(`(?i)\b(vacuum\s+into|attach\s+database|attach\s+')`)
	logMethods  = map[string]bool{
		"LogRead": true, "LogReadRetrievals": true, "LogActivity": true, "LogActivityWithStatus": true,
		"LogRetrieval": true, "LogRetrievals": true, "ActivitySince": true, "WAW": true, "ActiveWeeks": true,
		"RecentReads": true, "RecentHookRuns": true, "UsageLogReady": true,
	}
	logImports = []string{"/internal/usage", "/internal/usagerec"}
)

func TestLogTablesNeverLeaveTheMachine(t *testing.T) {
	var files []string
	for _, dir := range logIsolatedPackages {
		matches, err := filepath.Glob(filepath.Join(dir, "*.go"))
		if err != nil || len(matches) == 0 {
			t.Fatalf("%s: no Go files (%v); update the list", dir, err)
		}
		files = append(files, matches...)
	}
	for _, f := range logIsolatedCLIFiles {
		files = append(files, filepath.Join("..", "..", "cli", f))
	}
	checked := 0
	for _, path := range files {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		src, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("%s: %v; update the list", path, err)
		}
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, path, src, 0)
		if err != nil {
			t.Fatal(err)
		}
		checked++
		for _, imp := range f.Imports {
			p, _ := strconv.Unquote(imp.Path.Value)
			for _, banned := range logImports {
				if strings.HasSuffix(p, banned) {
					t.Errorf("%s imports %s", path, p)
				}
			}
		}
		ast.Inspect(f, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.BasicLit:
				if x.Kind != token.STRING {
					return true
				}
				s, err := strconv.Unquote(x.Value)
				if err != nil {
					s = x.Value
				}
				if m := logTableSQL.FindString(s); m != "" {
					t.Errorf("%s: SQL names a log table: %q", fset.Position(x.Pos()), m)
				}
				if m := wholeDBSQL.FindString(s); m != "" {
					t.Errorf("%s: SQL copies a database: %q", fset.Position(x.Pos()), m)
				}
			case *ast.SelectorExpr:
				if logMethods[x.Sel.Name] {
					t.Errorf("%s: calls %s", fset.Position(x.Pos()), x.Sel.Name)
				}
			}
			return true
		})
	}
	if checked < 20 {
		t.Fatalf("checked only %d files", checked)
	}
}

// The guard itself catches what it is meant to.
func TestLogIsolationGuardMatches(t *testing.T) {
	for _, s := range []string{"SELECT * FROM activity_log", "INSERT INTO retrievals (", "select x from hook_runs",
		"UPDATE sessions SET", "DELETE FROM log_meta"} {
		if !logTableSQL.MatchString(s) {
			t.Errorf("guard misses %q", s)
		}
	}
	for _, s := range []string{"VACUUM INTO '/tmp/x'", "ATTACH DATABASE 'x' AS y"} {
		if !wholeDBSQL.MatchString(s) {
			t.Errorf("guard misses %q", s)
		}
	}
	for _, s := range []string{"FROM facts", "the sessions of other agents", "fact_session"} {
		if logTableSQL.MatchString(s) {
			t.Errorf("guard flags %q", s)
		}
	}
}
