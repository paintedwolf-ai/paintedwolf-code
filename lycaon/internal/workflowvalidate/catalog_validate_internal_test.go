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
	for _, d := range pathDiags {
		if d.Code == "surface_missing_update_progress" {
			t.Fatalf("ModePaths reported bundled surface catalog error: %+v", d)
		}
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
