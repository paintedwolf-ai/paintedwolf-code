package workflowvalidate

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolsurface"
)

func TestModePathsDoesNotAppendBundledSurfaceCatalogErrors(t *testing.T) {
	orig := compileSurfacePlans
	compileSurfacePlans = func(int) (map[string]toolsurface.Plan, error) {
		return map[string]toolsurface.Plan{
			"synthetic-surface": toolsurface.Compile([]string{"edit", "read"}, nil),
			"paired-surface":    toolsurface.Compile([]string{"edit", "update_progress"}, nil),
		}, nil
	}
	t.Cleanup(func() { compileSurfacePlans = orig })

	root := configlayout.FindModuleRootFrom(".")
	userWorkflow := filepath.Join(t.TempDir(), "custom.yaml")
	body := `id: custom-check
version: 1.0.0
name: Custom check
description: Minimal valid workflow for path validation.
trigger: custom-check
request:
  question: What should this workflow investigate?
agents:
  - { id: implementer, tools: profile }
phases:
  - id: intake
    activity_label: Understanding the request
    coordinator_surface: await_user
    surface_template: agents/coordinator-surface-plan.md
    mode_refs: [await-user-input]
    complete_when: gates_satisfied
    gates: [hitl_consulted:intake]
    advance:
      when_gate_met: coordinator
    next: done
  - id: done
    activity_label: Wrapping up
    coordinator_surface: await_user
    surface_template: agents/coordinator-surface-plan.md
    mode_refs: [await-user-input]
    terminal: true
    complete_when: orchestration_complete
`
	testutil.FailErr(t, "write user workflow", os.WriteFile(userWorkflow, []byte(body), 0o600))

	pathDiags, err := ValidateCatalog(t.Context(), CatalogValidateOptions{
		ConfigRoot: root,
		Mode:       ModePaths,
		Paths:      []string{userWorkflow},
	})
	testutil.FailErr(t, "ValidateCatalog ModePaths", err)
	if len(pathDiags) != 0 {
		t.Fatalf("ModePaths reported diagnostics for valid workflow: %+v", pathDiags)
	}

	bundledDiags, err := ValidateCatalog(t.Context(), CatalogValidateOptions{
		ConfigRoot: root,
		Mode:       ModeBundled,
	})
	testutil.FailErr(t, "ValidateCatalog ModeBundled", err)
	var faults []string
	for _, d := range bundledDiags {
		if d.Code == "surface_missing_update_progress" {
			faults = append(faults, d.Message)
		}
	}
	if len(faults) != 1 || !strings.Contains(faults[0], "synthetic-surface") {
		t.Fatalf("ModeBundled surface faults = %q, want only synthetic-surface; all: %+v", faults, bundledDiags)
	}
}
