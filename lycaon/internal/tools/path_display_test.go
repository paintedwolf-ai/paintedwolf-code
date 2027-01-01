package tools_test

import (
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
)

// resolvedTempDir returns a temp directory with symlinks resolved, so root
// matching compares the same spelling the host canonicalizes to.
func resolvedTempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve temp dir", err)
	return dir
}

func dirDisplayContext(t *testing.T) (tools.ToolContext, string, string, string, string) {
	t.Helper()
	app, lib, scratch, output := resolvedTempDir(t), resolvedTempDir(t), resolvedTempDir(t), resolvedTempDir(t)
	tctx := tools.ToolContext{
		Source: tools.InvocationSource{
			Roots: []projectroot.RootRef{
				{ID: "app", Label: "app", Path: app, IsPrimary: true},
				{ID: "lib", Label: "lib", Path: lib},
			},
			ActiveRootID: "app",
		},
		Host: tools.InvocationHost{SessionScratchDir: scratch, SessionOutputDir: output},
	}
	return tctx, app, lib, scratch, output
}

func TestPathDisplayUsesSessionFolderSpellings(t *testing.T) {
	tctx, app, lib, scratch, output := dirDisplayContext(t)
	outside := resolvedTempDir(t)
	for _, tc := range []struct {
		name, dir, want string
	}{
		{"empty", "", ""},
		{"relative passes through", "src", "src"},
		{"session folder", filepath.Join(app, "src"), "src"},
		{"session folder itself", app, "."},
		{"other attached folder", filepath.Join(lib, "pkg"), "@lib/pkg"},
		{"scratch area", filepath.Join(scratch, "build"), "$scratch/build"},
		{"scratch area itself", scratch, "$scratch"},
		{"output area", filepath.Join(output, "report"), "$output/report"},
		{"outside every folder", outside, outside},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tctx.PathDisplay(tc.dir); got != tc.want {
				t.Fatalf("PathDisplay(%q) = %q, want %q", tc.dir, got, tc.want)
			}
		})
	}
}

func TestPathDisplayIgnoresUnsetAreas(t *testing.T) {
	tctx, app, _, _, _ := dirDisplayContext(t)
	tctx.Host = tools.InvocationHost{}
	if got := tctx.PathDisplay(filepath.Join(app, "src")); got != "src" {
		t.Fatalf("no session areas = %q, want src", got)
	}
}
