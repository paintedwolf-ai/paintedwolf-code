package reach_test

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/archlint/reach"
	"github.com/lycaon/lycaon/internal/testutil"
)

// Only the macOS file, which needs cgo, uses most of this program's functions.
func TestFunctionsNamedByAnUnloadedPlatformCountAsReached(t *testing.T) {
	dir := t.TempDir()
	for rel, body := range map[string]string{
		"go.mod":          "module example.com/host\n\ngo 1.24\n",
		"cmd/app/main.go": "package main\n\nimport \"example.com/host/box\"\n\nfunc main() { box.Start() }\n",
		"box/box.go": `package box

type Profile struct{}

func render() Profile { addRules(); return Profile{} }

func addRules() {}

func (Profile) Text() string { return "" }

func (Profile) Unused() {}

func unused() { onlyFromUnused() }

func onlyFromUnused() {}

func shadowed() {}
`,
		"box/start_linux.go": "package box\n\nfunc Start() {}\n",
		"box/start_darwin.go": `package box

// void apply(const char *text);
import "C"

import renamed "example.com/host/shared"

func Start() {
	shadowed := renamed.Limit()
	if shadowed > 0 {
		C.apply(C.CString(render().Text()))
	}
}
`,
		"shared/shared.go": "package shared\n\nfunc Limit() int { return inner() }\n\nfunc inner() int { return 1 }\n\nfunc Unused() {}\n",
	} {
		p := filepath.Join(dir, filepath.FromSlash(rel))
		testutil.FailErr(t, "mkdir "+rel, os.MkdirAll(filepath.Dir(p), 0o755))
		testutil.FailErr(t, "write "+rel, os.WriteFile(p, []byte(body), 0o600))
	}
	dead := func(unloaded ...string) []string {
		got, err := reach.Run(reach.Config{
			Dir: dir, Patterns: []string{"./cmd/..."}, Scope: []string{"./..."}, GOOS: []string{"linux"},
			Unloaded: unloaded, Report: regexp.MustCompile(`^example\.com/host/`),
		})
		testutil.FailErr(t, "reach.Run failed", err)
		var keys []string
		for _, f := range got {
			keys = append(keys, f.Key)
		}
		return keys
	}
	never := []string{
		"example.com/host/box.Profile.Unused", "example.com/host/box.onlyFromUnused", "example.com/host/box.shadowed",
		"example.com/host/box.unused", "example.com/host/shared.Unused",
	}
	if got := dead("darwin"); !slices.Equal(got, never) {
		t.Errorf("dead with the macOS files read = %v, want %v", got, never)
	}
	macOnly := []string{
		"example.com/host/box.Profile.Text", "example.com/host/box.addRules", "example.com/host/box.render",
		"example.com/host/shared.Limit", "example.com/host/shared.inner",
	}
	want := slices.Sorted(slices.Values(slices.Concat(never, macOnly)))
	if got := dead(); !slices.Equal(got, want) {
		t.Errorf("dead without them = %v, want %v", got, want)
	}
}
