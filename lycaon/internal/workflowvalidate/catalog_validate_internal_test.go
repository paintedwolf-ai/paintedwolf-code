package workflowvalidate

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workflowdiag"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestModePathsDoesNotAppendBundledSurfaceCatalogErrors(t *testing.T) {
	orig := surfaceProgressCheck
	surfaceProgressCheck = func() []api.ComposeValidationError {
		return []api.ComposeValidationError{
			workflowdiag.EmitDefault(
				workflowdiag.MustCode("surface_missing_update_progress"),
				"coordinator-surfaces.yaml",
				map[string]any{"surface": "synthetic-surface"},
			),
		}
	}
	t.Cleanup(func() { surfaceProgressCheck = orig })

	root := configlayout.FindModuleRootFrom(".")
	userWorkflow := filepath.Join(t.TempDir(), "custom.yaml")
	body := `workflow_format: 1
id: custom-check
version: 1.0.0
title: Custom Check
description: Minimal valid workflow for path validation.
phases:
  - id: work
    title: Work
    description: Do work.
    surface: coordinator-surface-general
    entry: true
    terminal: true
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
	found := false
	for _, d := range bundledDiags {
		if d.Code == "surface_missing_update_progress" {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("ModeBundled did not report bundled surface catalog error; got %+v", bundledDiags)
	}
}

func TestModePathsResolvesExtendsAcrossSiblingPaths(t *testing.T) {
	root := configlayout.FindModuleRootFrom(".")
	dir := t.TempDir()
	basePath := filepath.Join(dir, "base.yaml")
	childPath := filepath.Join(dir, "child.yaml")
	baseBody := `workflow_format: 1
id: sibling-base
version: 1.0.0
title: Sibling Base
description: Base workflow for sibling extends check.
phases:
  - id: work
    title: Work
    description: Do work.
    surface: coordinator-surface-general
    entry: true
    terminal: true
`
	childBody := `workflow_format: 1
id: sibling-child
version: 1.0.0
title: Sibling Child
description: Extends sibling base workflow.
extends: sibling-base@1.0.0
`
	testutil.FailErr(t, "write base workflow", os.WriteFile(basePath, []byte(baseBody), 0o600))
	testutil.FailErr(t, "write child workflow", os.WriteFile(childPath, []byte(childBody), 0o600))

	diags, err := ValidateCatalog(t.Context(), CatalogValidateOptions{
		ConfigRoot: root,
		Mode:       ModePaths,
		Paths:      []string{basePath, childPath},
	})
	testutil.FailErr(t, "ValidateCatalog ModePaths sibling extends", err)
	if len(diags) != 0 {
		t.Fatalf("ModePaths failed on valid sibling extends chain: %+v", diags)
	}
}
