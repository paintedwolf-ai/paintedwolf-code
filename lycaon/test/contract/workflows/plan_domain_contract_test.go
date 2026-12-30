package contract

import (
	"testing"

	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/testutil/vocabularytest"
	"github.com/lycaon/lycaon/internal/vocabulary"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	workflowvalidation "github.com/lycaon/lycaon/internal/workflow/validation"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

func TestPlanDomainIDsRegisteredOnBoot(t *testing.T) {
	t.Parallel()
	reg, err := conditions.NewDefaultRegistry(conditions.RegistryDeps{})
	contractcheck.FailErr(t, "build conditions registry", err)
	for _, id := range vocabularytest.DomainIDs("plan", "shipped") {
		if !reg.Has(id) {
			t.Fatalf("shipped plan domain id %q not registered", id)
		}
	}
}

func TestVocabularyExportPlanCatalogStatus(t *testing.T) {
	t.Parallel()
	reg, err := conditions.NewDefaultRegistry(conditions.RegistryDeps{})
	contractcheck.FailErr(t, "build conditions registry", err)
	planEntries := 0
	for _, row := range vocabulary.ExportCatalog() {
		if row.Domain != "plan" {
			continue
		}
		planEntries++
		if row.Status != "shipped" || row.Layer != "domain" {
			t.Fatalf("plan domain %q catalog = %+v", row.ID, row)
		}
		if !reg.Has(row.ID) {
			t.Fatalf("plan domain catalog entry %q is not registered in default conditions registry", row.ID)
		}
	}
	if planEntries == 0 {
		t.Fatal("expected at least one plan domain entry in vocabulary catalog")
	}
}

func TestValidateBundledAcceptsParameterizedPhasePredicate(t *testing.T) {
	t.Parallel()
	reg, err := conditions.NewDefaultRegistry(conditions.RegistryDeps{})
	contractcheck.FailErr(t, "build conditions registry", err)
	manifests := workflowdef.NewRegistry(map[string]workflowdef.Manifest{
		"phase-skip@1.0.0": workflowdef.FinalizeManifest(workflowdef.Manifest{
			ID:      "phase-skip",
			Version: "1.0.0",
			PhaseDefs: []workflowdef.PhaseDef{
				{ID: "research", CompleteWhen: "phase_skipped:research"},
			},
		}),
	})
	if diags := workflowvalidation.ValidateBundled(reg, manifests, nil); len(diags) > 0 {
		t.Fatalf("parameterized phase predicate should validate: %v", diags)
	}
}
