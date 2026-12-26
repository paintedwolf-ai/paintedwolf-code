package toolexecution

import (
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
)

// Retired-tool rules see project-relative paths for the active folder,
// @label/ for another attached folder, and full paths only outside all roots.
func TestRetiredCallsQualifyPathsAcrossFormsAndRoots(t *testing.T) {
	mainRoot := filepath.Join(t.TempDir(), "main")
	extraRoot := filepath.Join(t.TempDir(), "extra")
	outside := filepath.Join(t.TempDir(), "outside", "gone.txt")
	tc := tools.ToolContext{
		Source: tools.InvocationSource{
			ActiveRootID: "root-main",
			Roots: []projectroot.RootRef{
				{ID: "root-main", Label: "main", Path: mainRoot, IsPrimary: true},
				{ID: "root-extra", Label: "extra", Path: extraRoot},
			},
		},
	}

	cases := []struct {
		name     string
		absPath  string
		wantPath string
	}{
		{"main_direct", filepath.Join(mainRoot, "gone.txt"), "gone.txt"},
		{"main_dot_slash", filepath.Join(mainRoot, ".", "gone.txt"), "gone.txt"},
		{"main_subdir_after_cd", filepath.Join(mainRoot, "docs", "gone.txt"), "docs/gone.txt"},
		{"second_attached_folder", filepath.Join(extraRoot, "gone.txt"), "@extra/gone.txt"},
		{"outside_all_roots", outside, outside},
	}

	for _, tcCase := range cases {
		t.Run(tcCase.name, func(t *testing.T) {
			args := toolcontract.WithCommandPaths(map[string]any{}, toolcontract.CommandPaths{
				Writes: []string{tcCase.absPath},
			})
			calls := retiredCalls(tc, args)
			if len(calls) != 1 {
				t.Fatalf("retiredCalls len = %d, want 1", len(calls))
			}
			if got, _ := calls[0]["path"].(string); got != tcCase.wantPath {
				t.Fatalf("retiredCalls path = %q, want %q", got, tcCase.wantPath)
			}
			if tcCase.name != "main_direct" && tcCase.name != "main_dot_slash" {
				if got, _ := calls[0]["path"].(string); got == "gone.txt" {
					t.Fatalf("%s wrongly collapsed to main-root gone.txt", tcCase.name)
				}
			}
		})
	}
}
