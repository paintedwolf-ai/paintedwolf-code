package workflowvalidate_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workflowvalidate"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestValidateCatalogModePathsLoadError(t *testing.T) {
	root := configlayout.FindModuleRoot()
	dir := t.TempDir()

	badYAMLPath := filepath.Join(dir, "broken.yaml")
	testutil.FailErr(t, "write broken yaml", os.WriteFile(badYAMLPath, []byte("id: [\nunclosed"), 0o600))
	missingPath := filepath.Join(dir, "does-not-exist.yaml")

	for _, path := range []string{badYAMLPath, missingPath} {
		diags, err := workflowvalidate.ValidateCatalog(t.Context(), workflowvalidate.CatalogValidateOptions{
			ConfigRoot: root,
			Mode:       workflowvalidate.ModePaths,
			Paths:      []string{path},
		})
		testutil.FailErr(t, "ValidateCatalog", err)
		d := requireDiag(t, diags, "load_error", path, "")
		if strings.TrimSpace(d.Message) == "" {
			t.Fatalf("expected non-empty load_error message for %s", path)
		}
	}
}

func TestValidateCatalogModePathsExtendsError(t *testing.T) {
	root := configlayout.FindModuleRoot()
	dir := t.TempDir()
	path := filepath.Join(dir, "bad-extends.yaml")
	manifest := `id: custom-extends
version: 1.0.0
extends: nonexistent-base@9.9.9
phases:
  - id: only
    activity_label: Running
    coordinator_surface: await_user
    surface_template: agents/coordinator-surface-plan.md
    mode_refs: [await-user-input]
    complete_when: orchestration_complete
    terminal: true
`
	testutil.FailErr(t, "write extends manifest", os.WriteFile(path, []byte(manifest), 0o600))

	diags, err := workflowvalidate.ValidateCatalog(t.Context(), workflowvalidate.CatalogValidateOptions{
		ConfigRoot: root,
		Mode:       workflowvalidate.ModePaths,
		Paths:      []string{path},
	})
	testutil.FailErr(t, "ValidateCatalog", err)
	requireDiag(t, diags, "extends_error", path, "")
}

func TestValidateCatalogInvokeWorkflowClosure(t *testing.T) {
	root := configlayout.FindModuleRoot()

	t.Run("unresolved child workflow", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "invoke-missing.yaml")
		manifest := `id: custom-invoke-missing
version: 1.0.0
agents:
  - { id: implementer, tools: profile }
phases:
  - id: run
    activity_label: Running child
    coordinator_surface: await_user
    surface_template: agents/coordinator-surface-plan.md
    mode_refs: [await-user-input]
    invoke_workflow:
      workflow_id: nonexistent-child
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
		testutil.FailErr(t, "write invoke-missing manifest", os.WriteFile(path, []byte(manifest), 0o600))

		diags, err := workflowvalidate.ValidateCatalog(t.Context(), workflowvalidate.CatalogValidateOptions{
			ConfigRoot: root,
			Mode:       workflowvalidate.ModePaths,
			Paths:      []string{path},
		})
		testutil.FailErr(t, "ValidateCatalog", err)
		requireDiag(t, diags, "invoke_unresolved", path, "phases[run].invoke_workflow")
	})

	t.Run("child workflow also invokes a workflow", func(t *testing.T) {
		parentPath := filepath.Join(t.TempDir(), "parent.yaml")
		parentManifest := `id: nested-parent
version: 1.0.0
agents:
  - { id: implementer, tools: profile }
phases:
  - id: delegate
    activity_label: Delegating to child
    coordinator_surface: await_user
    surface_template: agents/coordinator-surface-plan.md
    mode_refs: [await-user-input]
    invoke_workflow:
      workflow_id: plan
      version: 1.0.1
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
		testutil.FailErr(t, "write parent manifest", os.WriteFile(parentPath, []byte(parentManifest), 0o600))

		diags, err := workflowvalidate.ValidateCatalog(t.Context(), workflowvalidate.CatalogValidateOptions{
			ConfigRoot: root,
			Mode:       workflowvalidate.ModePaths,
			Paths:      []string{parentPath},
		})
		testutil.FailErr(t, "ValidateCatalog", err)
		requireDiag(t, diags, "invoke_child_has_invoke", parentPath, "phases[delegate].invoke_workflow")
	})
}

func TestValidateCatalogMissingSurfaceTemplateAndInject(t *testing.T) {
	root := configlayout.FindModuleRoot()
	dir := t.TempDir()
	path := filepath.Join(dir, "missing-templates.yaml")
	manifest := `id: custom-missing-templates
version: 1.0.0
agents:
  - { id: implementer, tools: profile }
injects:
  - on: phase_enter
    effect: inform
    render: nonexistent-inject-guidance
phases:
  - id: only
    activity_label: Running
    coordinator_surface: await_user
    surface_template: agents/does-not-exist-surface.md
    mode_refs: [await-user-input]
    complete_when: orchestration_complete
    terminal: true
`
	testutil.FailErr(t, "write manifest", os.WriteFile(path, []byte(manifest), 0o600))

	diags, err := workflowvalidate.ValidateCatalog(t.Context(), workflowvalidate.CatalogValidateOptions{
		ConfigRoot: root,
		Mode:       workflowvalidate.ModePaths,
		Paths:      []string{path},
	})
	testutil.FailErr(t, "ValidateCatalog", err)
	requireDiag(t, diags, "missing_surface_template", path, "phases[only].surface_template")
	requireDiag(t, diags, "missing_kick", path, "injects[0]")
}

func TestValidateCatalogUnknownEvidenceKeys(t *testing.T) {
	root := configlayout.FindModuleRoot()
	dir := t.TempDir()
	path := filepath.Join(dir, "unknown-evidence.yaml")
	manifest := `id: custom-unknown-evidence
version: 1.0.0
agents:
  - { id: implementer, tools: profile }
phases:
  - id: review
    activity_label: Reviewing
    coordinator_surface: await_user
    surface_template: agents/coordinator-surface-plan.md
    mode_refs: [await-user-input]
    complete_when: gates_satisfied
    gates: [evidence_passed:nonexistent_gate_key]
    review_loop:
      evidence_key: nonexistent_review_key
    next: done
  - id: done
    activity_label: Done
    coordinator_surface: await_user
    surface_template: agents/coordinator-surface-plan.md
    mode_refs: [await-user-input]
    complete_when: orchestration_complete
    terminal: true
`
	testutil.FailErr(t, "write manifest", os.WriteFile(path, []byte(manifest), 0o600))

	diags, err := workflowvalidate.ValidateCatalog(t.Context(), workflowvalidate.CatalogValidateOptions{
		ConfigRoot: root,
		Mode:       workflowvalidate.ModePaths,
		Paths:      []string{path},
	})
	testutil.FailErr(t, "ValidateCatalog", err)
	requireDiag(t, diags, "unknown_evidence_key", path, "phases[review]")
	requireDiag(t, diags, "unknown_evidence_key", path, "phases[review].review_loop")
}

func TestValidateCatalogTopologyDiagnostics(t *testing.T) {
	root := configlayout.FindModuleRoot()
	dir := t.TempDir()
	path := filepath.Join(dir, "bad-topology.yaml")
	manifest := `id: custom-bad-topology
version: 1.0.0
topology: nonexistent-topology-id
agents:
  - { id: implementer, tools: profile }
phases:
  - id: bound
    activity_label: Working
    coordinator_surface: await_user
    surface_template: agents/coordinator-surface-plan.md
    mode_refs: [await-user-input]
    bind_topology_stage: stage_one
    complete_when: gates_satisfied
    gates: [hitl_consulted:bound]
    next: unbound
  - id: unbound
    activity_label: Waiting
    coordinator_surface: await_user
    surface_template: agents/coordinator-surface-plan.md
    mode_refs: [await-user-input]
    complete_when: gates_satisfied
    gates: [topology_stage_complete]
    next: done
  - id: done
    activity_label: Done
    coordinator_surface: await_user
    surface_template: agents/coordinator-surface-plan.md
    mode_refs: [await-user-input]
    complete_when: orchestration_complete
    terminal: true
`
	testutil.FailErr(t, "write manifest", os.WriteFile(path, []byte(manifest), 0o600))

	diags, err := workflowvalidate.ValidateCatalog(t.Context(), workflowvalidate.CatalogValidateOptions{
		ConfigRoot: root,
		Mode:       workflowvalidate.ModePaths,
		Paths:      []string{path},
	})
	testutil.FailErr(t, "ValidateCatalog", err)
	requireDiag(t, diags, "topology_missing", path, "topology")
	requireDiag(t, diags, "topology_missing", path, "phases[bound].bind_topology_stage")
	requireDiag(t, diags, "topology_stage_complete_unbound", path, "phases[unbound].gates")
}

func requireDiag(t *testing.T, diags []api.ComposeValidationError, code, path, field string) api.ComposeValidationError {
	t.Helper()
	for _, d := range diags {
		if d.Code == code && d.Path == path && d.Field == field {
			return d
		}
	}
	for _, d := range diags {
		t.Logf("diag: path=%q field=%q code=%q msg=%q", d.Path, d.Field, d.Code, d.Message)
	}
	t.Fatalf("expected diagnostic code=%q path=%q field=%q", code, path, field)
	return api.ComposeValidationError{}
}
