package workflowvalidate_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workflowdiag"
	"github.com/lycaon/lycaon/internal/workflowvalidate"
)

// Validate authored dependencies as a catalog batch. A failed lookup in one
// manifest must neither abort the others nor attribute a diagnostic to them.
func TestCatalogReportsEachUnresolvedDependencyAtItsSource(t *testing.T) {
	root := configlayout.FindModuleRoot()
	dir := t.TempDir()
	var paths []string
	want := map[string]string{}
	for _, tc := range []struct {
		code string
		body string
	}{
		{"", thirdPartyGolden},
		{"load_error", "id: [\n"},
		{"extends_error", "extends: no-such-workflow@1.0.0\n" + thirdPartyGolden},
		{"missing_surface_template", strings.Replace(thirdPartyGolden, "agents/coordinator-surface-plan.md", "agents/unavailable.md", 1)},
		{"topology_missing", "topology: absent-topology\n" + strings.Replace(thirdPartyGolden, "    next: done", "    bind_topology_stage: missing\n    next: done", 1)},
		{"invoke_unresolved", strings.Replace(thirdPartyGolden, "    gates: [hitl_consulted:intake]", "    gates: [child_run_complete]\n    invoke_workflow: {workflow_id: unavailable, version: 1.0.0, blueprint: inherit}\n    invoke_trigger: phase_enter", 1)},
	} {
		path := filepath.Join(dir, "workflow-"+tc.code+".yaml")
		testutil.FailErr(t, "write workflow", os.WriteFile(path, []byte(tc.body), 0o600))
		paths = append(paths, path)
		if tc.code != "" {
			want[path] = string(workflowdiag.MustCode(tc.code))
		}
	}
	diags, err := workflowvalidate.ValidateCatalog(t.Context(), workflowvalidate.CatalogValidateOptions{
		ConfigRoot: root, Mode: workflowvalidate.ModePaths, Paths: paths,
	})
	testutil.FailErr(t, "validate workflows", err)
	for _, d := range diags {
		if d.Path == paths[0] {
			t.Errorf("valid workflow received %q", d.Code)
		}
		if want[d.Path] == d.Code {
			delete(want, d.Path)
		}
	}
	if len(want) != 0 {
		t.Fatalf("missing diagnostics %v, got %+v", want, diags)
	}
}
