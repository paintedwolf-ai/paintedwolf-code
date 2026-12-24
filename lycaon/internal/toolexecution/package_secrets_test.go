package toolexecution

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/admissiontest"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
)

// A package run reads no protected file of the project, whatever the project
// looks like and wherever its folders are.
func TestPackageRunReadsNoProtectedProjectFile(t *testing.T) {
	admissiontest.Enable(t)
	home := fspath.CanonicalPath(t.TempDir())
	t.Setenv("HOME", home)
	for _, project := range []string{filepath.Join(home, "work", "project"), filepath.Join(home, "Documents", "project")} {
		second := project + "-second"
		unlistable := filepath.Join(project, "unlistable")
		large := filepath.Join(project, "a-large-folder")
		testutil.FailErr(t, "create large folder", os.MkdirAll(large, 0o700))
		for i := range 20_001 {
			testutil.FailErr(t, "fill large folder", os.WriteFile(filepath.Join(large, strconv.Itoa(i)), nil, 0o600))
		}
		secrets := []string{
			filepath.Join(project, ".env"),
			filepath.Join(project, "deep", "er", "server.pem"),
			filepath.Join(unlistable, "credentials"),
			filepath.Join(second, ".env"),
		}
		for _, path := range secrets {
			testutil.FailErr(t, "create folder", os.MkdirAll(filepath.Dir(path), 0o700))
			testutil.FailErr(t, "write protected file", os.WriteFile(path, []byte("fixture"), 0o600))
		}
		testutil.FailErr(t, "close folder to listing", os.Chmod(unlistable, 0o300))
		t.Cleanup(func() { _ = os.Chmod(unlistable, 0o700) })

		for access, readOnly := range map[string]bool{"writable": false, "read-only": true} {
			t.Run(filepath.Base(filepath.Dir(project))+"/"+access, func(t *testing.T) {
				rules := packageRunBoundary(t, tools.InvocationSource{
					Roots:        []projectroot.RootRef{{ID: "first", Path: project, IsPrimary: true}, {ID: "second", Path: second}},
					ActiveRootID: "first", ReadOnly: readOnly,
				}, filepath.Join(home, "scratch"))
				for _, path := range secrets {
					if rules.Verdict(confine.AccessRead, path).Allowed {
						t.Errorf("the package run may read %s", path)
					}
				}
			})
		}
	}
}

func packageRunBoundary(t *testing.T, source tools.InvocationSource, scratch string) confine.FilesystemRules {
	t.Helper()
	testutil.FailErr(t, "create scratch", os.MkdirAll(scratch, 0o700))
	tc := tools.ToolContext{
		Invocation: tools.Invocation{Contract: toolcontract.Contract{Capabilities: toolcontract.CapabilityPackageExecution}},
		Source:     source, Host: tools.InvocationHost{SessionScratchDir: scratch},
	}
	boundary := NewExecutor(nil, nil, "").Boundary
	testutil.FailErr(t, "recognize the package run", boundary.preflightPackageExecution(t.Context(), "command", "", map[string]any{"command": "luarocks install luasocket"}, &tc))
	if tc.Files.PackageExecution == nil {
		t.Fatal("the install was not recognized as a package run")
	}
	request := hitl.ActionConfineRequest(tools.ActionConfineInputsForContext(tc, nil))
	request.ReadOnlyProject = source.ReadOnly
	box, ok := confine.DefaultConfinement(request)
	if !ok {
		t.Skip("this platform has no sandbox")
	}
	return confine.BoundaryOf(box).Filesystem
}
