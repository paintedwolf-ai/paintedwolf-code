package reach_test

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"

	"github.com/lycaon/lycaon/internal/archlint/reach"
	"github.com/lycaon/lycaon/internal/testutil"
)

// fixtureFindings runs reach over the fixture and returns kind and key → position.
func fixtureFindings(t *testing.T, queried ...string) map[string]string {
	t.Helper()
	dir, err := filepath.Abs("testdata/fixture")
	testutil.FailErr(t, "filepath.Abs failed", err)
	got, err := reach.Run(reach.Config{
		Dir:      dir,
		Patterns: []string{"./cmd/..."},
		Scope:    []string{"./..."},
		GOOS:     []string{"linux", "darwin"},
		Report:   regexp.MustCompile(`^example\.com/fixture/`),
		Skip:     []*regexp.Regexp{regexp.MustCompile(`test$`)},
		Schema:   filepath.Join(dir, "schema.sql"),
		Queried:  queried,
	})
	testutil.FailErr(t, "reach.Run failed", err)
	keys := map[string]string{}
	for _, f := range got {
		keys[f.Kind+" "+f.Key] = f.Pos
	}
	return keys
}

func TestRunReportsUnreachableDeclarationsKeysAndTables(t *testing.T) {
	keys := fixtureFindings(t, "example.com/fixture/store.querySchema")
	want := []string{
		"dead-func example.com/fixture/store.WithTenant",
		"dead-func example.com/fixture/store.liveRepo.Stats",
		"dead-func example.com/fixture/store.memoryRepo.Extra",
		"dead-func example.com/fixture/store.unusedLinux@platform_darwin.go",
		"dead-func example.com/fixture/store.unusedLinux@platform_linux.go",
		"dead-func example.com/fixture/orphan.Unused",
		"unused-declaration example.com/fixture/orphan.Limit",
		"unused-declaration example.com/fixture/store.impl",
		"unused-declaration example.com/fixture/store.memoryRepo",
		"unused-declaration example.com/fixture/store.sealed",
		"unused-declaration example.com/fixture/store.selfNode",
		"unused-declaration example.com/fixture/store.tenantLimit",
		"unset-context-key example.com/fixture/store.tenantKey",
		"write-only-column cache.stamp",
		"write-only-column tags.note",
		"write-only-table audit",
		"write-only-table events",
	}
	for _, k := range want {
		if _, ok := keys[k]; !ok {
			t.Errorf("missing %s in %v", k, keys)
		}
	}
	if len(keys) != len(want) {
		t.Errorf("findings = %v, want exactly %v", keys, want)
	}
	if pos := keys["write-only-table audit"]; pos != "schema.sql:3" {
		t.Errorf("audit position = %q", pos)
	}
}

// Users read a queried schema's columns. A table of the same name in another
// store is still judged, and a schema that is not named is judged in full.
func TestQueriedSchemaColumnsNeedNoReader(t *testing.T) {
	queried := []string{"write-only-column answers.score", "write-only-column cache.origin"}
	named := fixtureFindings(t, "example.com/fixture/store.querySchema")
	unnamed := fixtureFindings(t)
	for _, k := range queried {
		if _, ok := named[k]; ok {
			t.Errorf("%s reported for a queried schema", k)
		}
		if _, ok := unnamed[k]; !ok {
			t.Errorf("missing %s in %v", k, unnamed)
		}
	}
	if _, ok := named["write-only-column cache.stamp"]; !ok {
		t.Errorf("the queried schema hides a stored column of the same name: %v", named)
	}
	if len(unnamed) != len(named)+len(queried) {
		t.Errorf("findings = %v without the name, %v with it", unnamed, named)
	}
}

func TestRunRefusesAProgramWithoutMains(t *testing.T) {
	dir, err := filepath.Abs("testdata/fixture")
	testutil.FailErr(t, "filepath.Abs failed", err)
	if _, err := reach.Run(reach.Config{Dir: dir, Patterns: []string{"./store"}, GOOS: []string{"linux"}}); err == nil {
		t.Fatal("a load with no main package must fail")
	}
	if _, err := reach.Run(reach.Config{Dir: dir, Patterns: []string{"./cmd/..."}}); err == nil {
		t.Fatal("a run with no GOOS must fail")
	}
}

func TestVTabDeclareExcludedFromWriteOnlyColumns(t *testing.T) {
	dir := t.TempDir()
	write := func(rel, body string) {
		p := filepath.Join(dir, filepath.FromSlash(rel))
		testutil.FailErr(t, "mkdir "+rel, os.MkdirAll(filepath.Dir(p), 0o755))
		testutil.FailErr(t, "write "+rel, os.WriteFile(p, []byte(body), 0o600))
	}
	write("vtabstub/go.mod", "module modernc.org/sqlite\n\ngo 1.24\n")
	write("vtabstub/vtab/vtab.go", "package vtab\n\ntype Context struct{}\n\nfunc (Context) Declare(string) error { return nil }\n")
	write("app/go.mod", "module example.com/vtabapp\n\ngo 1.24\n\nrequire modernc.org/sqlite v0.0.0\n\nreplace modernc.org/sqlite => ../vtabstub\n")
	write("app/schema.sql", "")
	write("app/cmd/app/main.go", `package main

import "modernc.org/sqlite/vtab"

func execSQL(string) {}

func main() {
	var c vtab.Context
	_ = c.Declare("CREATE TABLE undeclared(gone)")
	execSQL("CREATE TABLE stored(unused)")
}
`)
	got, err := reach.Run(reach.Config{
		Dir:      filepath.Join(dir, "app"),
		Patterns: []string{"./cmd/..."},
		Scope:    []string{"./..."},
		GOOS:     []string{"linux"},
		Report:   regexp.MustCompile(`^example\.com/vtabapp/`),
		Schema:   filepath.Join(dir, "app", "schema.sql"),
	})
	testutil.FailErr(t, "reach.Run failed", err)
	keys := map[string]bool{}
	for _, f := range got {
		keys[f.Kind+" "+f.Key] = true
	}
	if keys["write-only-column undeclared.gone"] {
		t.Errorf("virtual-table declaration reported as write-only column: %v", got)
	}
	if !keys["write-only-column stored.unused"] {
		t.Errorf("stored CREATE TABLE column missing from findings: %v", got)
	}
}
