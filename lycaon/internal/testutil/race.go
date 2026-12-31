package testutil

import (
	"flag"
	"fmt"
	"go/ast"
	"go/build"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"
)

// SkipIfRace skips tests the detector cannot check: instrumentation breaks them, or they start
// no goroutines and only pay its slowdown.
func SkipIfRace(t testing.TB, reason string) {
	t.Helper()
	if RaceEnabled {
		t.Skipf("skipped under -race: %s", reason)
	}
}

// SelectRaceTests sets the default race tests without overriding a targeted run.
// It validates every name against the calling package's active top-level tests.
func SelectRaceTests(names ...string) {
	validateRaceTests(names)
	if !RaceEnabled {
		return
	}
	if !flag.Parsed() {
		flag.Parse()
	}
	explicit := false
	flag.Visit(func(f *flag.Flag) {
		explicit = explicit || f.Name == "test.run" || f.Name == "test.bench"
	})
	if !explicit {
		if err := flag.Set("test.run", "^("+strings.Join(names, "|")+")$"); err != nil {
			panic(err)
		}
	}
}

func validateRaceTests(names []string) {
	if len(names) == 0 {
		panic("SelectRaceTests: at least one test name is required")
	}
	dir, ok := callerPackageDir(2)
	if !ok {
		return
	}
	active, err := activeTopLevelTests(dir)
	if err != nil {
		panic(fmt.Sprintf("SelectRaceTests: inspect tests in %s: %v", dir, err))
	}
	var missing []string
	for _, name := range names {
		if !active[name] {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		panic(fmt.Sprintf("SelectRaceTests: unknown or inactive top-level test(s) in %s: %s", dir, strings.Join(missing, ", ")))
	}
}

// callerPackageDir finds the folder that holds the caller's source file. A test
// binary that a test starts again as a helper runs elsewhere, often confined,
// and finds none; the names were checked when go test started the package.
func callerPackageDir(skip int) (string, bool) {
	_, file, _, ok := runtime.Caller(skip + 1)
	if !ok {
		return "", false
	}
	dirs := []string{filepath.Dir(file)}
	if wd, err := os.Getwd(); err == nil {
		dirs = append(dirs, wd) // -trimpath leaves no usable folder in file
	}
	for _, dir := range dirs {
		if info, err := os.Stat(filepath.Join(dir, filepath.Base(file))); err == nil && info.Mode().IsRegular() {
			return dir, true
		}
	}
	return "", false
}

func activeTopLevelTests(dir string) (map[string]bool, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	ctx := build.Default
	if RaceEnabled {
		ctx.BuildTags = append(append([]string(nil), ctx.BuildTags...), "race")
	}
	fset := token.NewFileSet()
	tests := make(map[string]bool)
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), "_test.go") {
			continue
		}
		match, err := ctx.MatchFile(dir, entry.Name())
		if err != nil {
			return nil, err
		}
		if !match {
			continue
		}
		file, err := parser.ParseFile(fset, filepath.Join(dir, entry.Name()), nil, 0)
		if err != nil {
			return nil, err
		}
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Recv != nil || fn.Name == nil {
				continue
			}
			if isTopLevelTestFunc(fn) {
				tests[fn.Name.Name] = true
			}
		}
	}
	return tests, nil
}

func isTopLevelTestFunc(fn *ast.FuncDecl) bool {
	name := fn.Name.Name
	if !strings.HasPrefix(name, "Test") || name == "TestMain" {
		return false
	}
	if len(name) > len("Test") {
		r, _ := utf8.DecodeRuneInString(name[len("Test"):])
		if unicode.IsLower(r) {
			return false
		}
	}
	if fn.Type.Results != nil && len(fn.Type.Results.List) > 0 {
		return false
	}
	return fn.Type.Params != nil && len(fn.Type.Params.List) == 1 && len(fn.Type.Params.List[0].Names) <= 1
}
