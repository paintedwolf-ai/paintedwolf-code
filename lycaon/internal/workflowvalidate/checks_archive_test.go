package workflowvalidate

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
)

func TestCheckArchivedGuidanceDetectsUnsealedRender(t *testing.T) {
	path := "archive/sealed-flow/workflow.yaml"
	manifest := workflowdef.Manifest{
		ID:      "sealed-flow",
		Version: "1.0.0",
		Injects: []anchor.WorkflowInject{
			{Render: ""},
			{Render: "unsealed-guidance"},
		},
	}

	diags := checkArchivedGuidance(path, manifest)
	if len(diags) != 1 {
		t.Fatalf("expected 1 diagnostic for unsealed archive guidance, got %+v", diags)
	}
	d := diags[0]
	if d.Code != "load_error" || d.Path != path || d.Field != "" {
		t.Fatalf("unexpected diagnostic metadata: path=%q field=%q code=%q", d.Path, d.Field, d.Code)
	}
	if !strings.Contains(d.Message, "unsealed-guidance") {
		t.Fatalf("expected diagnostic message to mention unsealed guidance, got %q", d.Message)
	}
}

func TestCheckReviewLoopBundledMissingFixture(t *testing.T) {
	manifest := workflowdef.Manifest{
		ID:      "bundled-review",
		Version: "1.0.0",
		PhaseDefs: []workflowdef.PhaseDef{
			{
				ID: "review",
				ReviewLoop: &workflowdef.ReviewLoopDef{
					EvidenceKey: "missing_fixture_key",
				},
			},
		},
	}

	diags := checkReviewLoopBundled(CatalogValidateOptions{ConfigRoot: t.TempDir()}, manifest)
	if len(diags) != 1 {
		t.Fatalf("expected 1 review_loop_incomplete diagnostic, got %+v", diags)
	}
	d := diags[0]
	if d.Code != "review_loop_incomplete" || d.Field != "phases[review].review_loop" {
		t.Fatalf("unexpected diagnostic: %+v", d)
	}
}
