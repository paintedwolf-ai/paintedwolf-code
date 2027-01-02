package workflowvalidate_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workflowvalidate"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestModePathsAndModeProjectParity(t *testing.T) {
	root := configlayout.FindModuleRoot()
	t.Run("missing child_next target rejected in both modes once", func(t *testing.T) {
		testParityMissingChildNext(t, root)
	})
	t.Run("missing request rejected in both modes", func(t *testing.T) {
		testParityMissingRequest(t, root)
	})
	t.Run("unreachable phase and errors inside it reported in both modes once", func(t *testing.T) {
		testParityUnreachablePhase(t, root)
	})
	t.Run("unreadable project reports load_error in checkInvoke", func(t *testing.T) {
		testParityUnreadableProjectInvoke(t, root)
	})
}

func testParityMissingChildNext(t *testing.T, root string) {
	yaml := `id: parity-child-next
version: 1.0.0
name: Parity child_next
description: Missing child_next target
trigger: parity-child-next
request:
  question: What should this workflow do?
agents:
  - { id: implementer, tools: profile }
phases:
  - id: start
    activity_label: Starting
    coordinator_surface: await_user
    surface_template: agents/coordinator-surface-plan.md
    mode_refs: [await-user-input]
    complete_when: gates_satisfied
    gates: [hitl_consulted:start]
    next: done
    child_next: nonexistent_child
  - id: done
    activity_label: Done
    coordinator_surface: await_user
    surface_template: agents/coordinator-surface-plan.md
    mode_refs: [await-user-input]
    complete_when: orchestration_complete
    terminal: true
`
	pathDiags := validateSinglePath(t, root, "parity-child-next.yaml", yaml)
	projDiags := validateProjectOverlay(t, root, "parity-child-next", yaml)

	count := 0
	for _, d := range pathDiags {
		if d.Code == "phase_dangling_next" && d.Field == "phases[start].child_next" {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("ModePaths expected 1 phase_dangling_next for child_next, got %d (%+v)", count, pathDiags)
	}
	if len(projDiags) == 0 {
		t.Fatalf("ModeProject expected error for missing child_next, got none")
	}
}

func testParityMissingRequest(t *testing.T, root string) {
	yaml := `id: parity-missing-request
version: 1.0.0
name: Parity missing request
description: Missing request block
trigger: parity-missing-request
agents:
  - { id: implementer, tools: profile }
phases:
  - id: only
    activity_label: Running
    coordinator_surface: await_user
    surface_template: agents/coordinator-surface-plan.md
    mode_refs: [await-user-input]
    complete_when: orchestration_complete
    terminal: true
`
	pathDiags := validateSinglePath(t, root, "parity-missing-request.yaml", yaml)
	projDiags := validateProjectOverlay(t, root, "parity-missing-request", yaml)

	foundPath := false
	for _, d := range pathDiags {
		if d.Field == "request" {
			foundPath = true
		}
	}
	if !foundPath {
		t.Fatalf("ModePaths expected diagnostic on field 'request', got %+v", pathDiags)
	}
	if len(projDiags) == 0 {
		t.Fatalf("ModeProject expected error for missing request, got none")
	}
}

func testParityUnreachablePhase(t *testing.T, root string) {
	yaml := `id: parity-unreachable-error
version: 1.0.0
name: Parity unreachable
description: Unreachable phase with broken surface template
trigger: parity-unreachable-error
request:
  question: What should this workflow do?
agents:
  - { id: implementer, tools: profile }
phases:
  - id: start
    activity_label: Starting
    coordinator_surface: await_user
    surface_template: agents/coordinator-surface-plan.md
    mode_refs: [await-user-input]
    complete_when: gates_satisfied
    gates: [hitl_consulted:start]
    next: done
  - id: orphan
    activity_label: Orphan
    coordinator_surface: await_user
    surface_template: agents/does-not-exist-orphan.md
    mode_refs: [await-user-input]
    complete_when: gates_satisfied
    gates: [hitl_consulted:orphan]
    next: done
  - id: done
    activity_label: Done
    coordinator_surface: await_user
    surface_template: agents/coordinator-surface-plan.md
    mode_refs: [await-user-input]
    complete_when: orchestration_complete
    terminal: true
`
	for _, mode := range []string{"ModePaths", "ModeProject"} {
		var diags []string
		rawDiags := validateSinglePath(t, root, "parity-unreachable.yaml", yaml)
		if mode == "ModeProject" {
			rawDiags = validateProjectOverlay(t, root, "parity-unreachable-error", yaml)
		}
		unreachableCount := 0
		missingTmplCount := 0
		for _, d := range rawDiags {
			diags = append(diags, d.Code+":"+d.Field)
			if d.Code == "phase_unreachable" && d.Field == "phases[orphan]" {
				unreachableCount++
			}
			if d.Code == "missing_surface_template" && d.Field == "phases[orphan].surface_template" {
				missingTmplCount++
			}
		}
		if unreachableCount != 1 {
			t.Fatalf("%s expected 1 phase_unreachable for phases[orphan], got %d (%v)", mode, unreachableCount, diags)
		}
		if missingTmplCount != 1 {
			t.Fatalf("%s expected 1 missing_surface_template for phases[orphan].surface_template, got %d (%v)", mode, missingTmplCount, diags)
		}
	}
}

func testParityUnreadableProjectInvoke(t *testing.T, root string) {
	project := t.TempDir()
	brokenDir := filepath.Join(project, settingsoverlay.DirName(), "workflows", "broken")
	testutil.FailErr(t, "mkdir broken", os.MkdirAll(brokenDir, 0o750))
	testutil.FailErr(t, "write broken", os.WriteFile(filepath.Join(brokenDir, "workflow.yaml"), []byte("id: [\nunclosed"), 0o600))

	dir := t.TempDir()
	path := filepath.Join(dir, "invoker.yaml")
	yaml := `id: parity-invoke-broken-project
version: 1.0.0
name: Invoker
description: Invokes a child workflow
trigger: parity-invoke-broken-project
request:
  question: What should this workflow do?
agents:
  - { id: implementer, tools: profile }
phases:
  - id: run
    activity_label: Running child
    coordinator_surface: await_user
    surface_template: agents/coordinator-surface-plan.md
    mode_refs: [await-user-input]
    invoke_workflow:
      workflow_id: plan
      version: 1.0.0
      blueprint: none
    complete_when: gates_satisfied
    gates: [child_run_complete]
    next: done
  - id: done
    activity_label: Done
    coordinator_surface: await_user
    surface_template: agents/coordinator-surface-plan.md
    mode_refs: [await-user-input]
    complete_when: orchestration_complete
    terminal: true
`
	testutil.FailErr(t, "write invoker", os.WriteFile(path, []byte(yaml), 0o600))
	diags, err := workflowvalidate.ValidateCatalog(t.Context(), workflowvalidate.CatalogValidateOptions{
		ConfigRoot: root,
		ProjectDir: project,
		Mode:       workflowvalidate.ModePaths,
		Paths:      []string{path},
	})
	testutil.FailErr(t, "ValidateCatalog", err)
	found := false
	for _, d := range diags {
		if d.Code == "load_error" && d.Field == "invoke_workflow" {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected load_error on invoke_workflow when project cannot be read, got %+v", diags)
	}
}

func validateSinglePath(t *testing.T, root, name, yaml string) []api.ComposeValidationError {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	testutil.FailErr(t, "write manifest", os.WriteFile(path, []byte(yaml), 0o600))
	diags, err := workflowvalidate.ValidateCatalog(t.Context(), workflowvalidate.CatalogValidateOptions{
		ConfigRoot: root,
		Mode:       workflowvalidate.ModePaths,
		Paths:      []string{path},
	})
	testutil.FailErr(t, "ValidateCatalog ModePaths", err)
	return diags
}

func validateProjectOverlay(t *testing.T, root, id, yaml string) []api.ComposeValidationError {
	t.Helper()
	project := t.TempDir()
	overlayDir := filepath.Join(project, settingsoverlay.DirName(), "workflows", id)
	testutil.FailErr(t, "mkdir overlay", os.MkdirAll(overlayDir, 0o750))
	testutil.FailErr(t, "write overlay", os.WriteFile(filepath.Join(overlayDir, "workflow.yaml"), []byte(yaml), 0o600))
	diags, err := workflowvalidate.ValidateCatalog(t.Context(), workflowvalidate.CatalogValidateOptions{
		ConfigRoot: root,
		ProjectDir: project,
		Mode:       workflowvalidate.ModeProject,
	})
	testutil.FailErr(t, "ValidateCatalog ModeProject", err)
	return diags
}
