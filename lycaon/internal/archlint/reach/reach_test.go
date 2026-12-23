package reach_test

import (
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"testing"

	"github.com/lycaon/lycaon/internal/archlint/reach"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestRunReportsUnreachableDeclarationsKeysAndTables(t *testing.T) {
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
	})
	testutil.FailErr(t, "reach.Run failed", err)
	keys := map[string]string{}
	for _, f := range got {
		keys[f.Kind+" "+f.Key] = f.Pos
	}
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
		"unused-declaration example.com/fixture/store.tenantLimit",
		"unset-context-key example.com/fixture/store.tenantKey",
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

func TestRunMatchesFindingsAcrossSymlinkedRoots(t *testing.T) {
	realTestdata, err := filepath.Abs("testdata")
	testutil.FailErr(t, "resolve testdata", err)
	realDir := filepath.Join(realTestdata, "fixture")
	baseCfg := func(dir, schema string) reach.Config {
		return reach.Config{
			Dir:      dir,
			Patterns: []string{"./cmd/..."},
			Scope:    []string{"./..."},
			GOOS:     []string{"linux", "darwin"},
			Report:   regexp.MustCompile(`^example\.com/fixture/`),
			Skip:     []*regexp.Regexp{regexp.MustCompile(`test$`)},
			Schema:   schema,
		}
	}
	want, err := reach.Run(baseCfg(realDir, filepath.Join(realDir, "schema.sql")))
	testutil.FailErr(t, "reach.Run on real path", err)

	tmp := t.TempDir()
	directLink := filepath.Join(tmp, "fixture-link")
	testutil.FailErr(t, "create direct symlink", os.Symlink(realDir, directLink))
	parentLink := filepath.Join(tmp, "testdata-link")
	testutil.FailErr(t, "create ancestor symlink", os.Symlink(realTestdata, parentLink))
	nestedDir := filepath.Join(parentLink, "fixture")

	for _, tc := range []struct {
		name   string
		dir    string
		schema string
	}{
		{name: "direct symlinked root and schema", dir: directLink, schema: filepath.Join(directLink, "schema.sql")},
		{name: "symlinked ancestor root and schema", dir: nestedDir, schema: filepath.Join(nestedDir, "schema.sql")},
		{name: "symlinked root with real schema", dir: directLink, schema: filepath.Join(realDir, "schema.sql")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := reach.Run(baseCfg(tc.dir, tc.schema))
			testutil.FailErr(t, "reach.Run through symlink", err)
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("findings = %+v, want %+v", got, want)
			}
		})
	}
}
