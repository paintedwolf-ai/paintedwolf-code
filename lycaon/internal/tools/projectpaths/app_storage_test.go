package projectpaths_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

// A refusal tells the app's own storage from any other place outside the
// project, for reads and writes alike and also when a link leads there.
func TestARefusalTellsTheAppsOwnStorageApart(t *testing.T) {
	project, outside := t.TempDir(), t.TempDir()
	for _, dir := range []string{project, outside} {
		recovery := filepath.Join(dir, ".paintedwolf", "recovery")
		testutil.FailErr(t, "create the recovery folder", errors.Join(os.MkdirAll(recovery, 0o755), os.WriteFile(filepath.Join(recovery, "project.db"), nil, 0o600)))
	}
	testutil.FailErr(t, "link the recovery folder", os.Symlink(filepath.Join(project, ".paintedwolf", "recovery"), filepath.Join(project, "kept")))
	tc := tools.ToolContext{Source: tools.InvocationSource{
		Roots: []projectroot.RootRef{{ID: "root", Path: project, IsPrimary: true}}, ActiveRootID: "root",
	}}
	for path, want := range map[string]bool{
		".paintedwolf/recovery/project.db": true,
		"kept/project.db":                  true,
		filepath.Join(outside, ".paintedwolf", "recovery", "project.db"): true,
		filepath.Join(outside, "notes.txt"):                              false,
		filepath.Join("..", filepath.Base(outside), "notes.txt"):         false,
	} {
		_, read := projectpaths.ResolveRead(t.Context(), nil, tc, path)
		_, write := projectpaths.ResolveWrite(t.Context(), nil, tc, path)
		for use, err := range map[string]error{"read": read, "write": write} {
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
