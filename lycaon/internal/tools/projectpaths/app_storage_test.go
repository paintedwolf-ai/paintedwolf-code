package projectpaths_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

// A refusal tells the app's own storage from any other place outside the
// project, for reads and writes alike. A relative write that names a recovery
// folder has its own refusal.
func TestARefusalTellsTheAppsOwnStorageApart(t *testing.T) {
	// The attached library and the project lie at different depths.
	project, outside := t.TempDir(), t.TempDir()
	library := filepath.Join(outside, "deep", "library")
	testutil.FailErr(t, "create the library", os.MkdirAll(library, 0o755))
	for _, dir := range []string{project, outside} {
		recovery := filepath.Join(dir, ".paintedwolf", "recovery")
		testutil.FailErr(t, "create the recovery folder", errors.Join(os.MkdirAll(recovery, 0o755), os.WriteFile(filepath.Join(recovery, "project.db"), nil, 0o600)))
	}
	tc := tools.ToolContext{Source: tools.InvocationSource{
		Roots: []projectroot.RootRef{{ID: "root", Path: project, IsPrimary: true}, {ID: "library", Label: "library", Path: library}}, ActiveRootID: "root",
	}}
	own := ".paintedwolf/recovery/project.db"
	for path, want := range map[string]bool{
		own:                                 true,
		filepath.Join(outside, own):         true,
		"@library/../../" + own:             true,
		"@library/../../notes.txt":          false,
		filepath.Join(outside, "notes.txt"): false,
		filepath.Join("..", filepath.Base(outside), "notes.txt"): false,
	} {
		_, read := projectpaths.ResolveRead(t.Context(), nil, tc, path)
		refusals := map[string]error{"read": read}
		if filepath.IsAbs(path) || !strings.HasSuffix(path, own) {
			_, refusals["write"] = projectpaths.ResolveWrite(t.Context(), nil, tc, path)
		}
		for use, err := range refusals {
			reject := toolrejection.AsToolReject(err)
			if reject == nil || reject.Code != policycode.SurveyPathEscape {
				t.Errorf("%s %s: %v, want a refusal outside the project", use, path, err)
				continue
			}
			if got := reject.Data["app_storage"]; got != want {
				t.Errorf("%s %s: app storage = %v, want %t", use, path, got, want)
			}
		}
	}
}
