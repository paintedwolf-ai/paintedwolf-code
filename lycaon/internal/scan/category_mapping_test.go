package scan

import (
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestCategoryEvidenceMappingContract(t *testing.T) {
	securityCategories := []api.ScanCategory{
		api.ScanCategorySecurity,
		api.ScanCategorySAST,
		api.ScanCategorySCA,
		api.ScanCategoryContainer,
		api.ScanCategorySecret,
	}
	verifyCategories := []api.ScanCategory{
		api.ScanCategoryLint,
		api.ScanCategoryTypes,
		api.ScanCategoryStyle,
		api.ScanCategoryLicense,
		api.ScanCategoryCustom,
	}

	for _, c := range securityCategories {
		if got := evidenceTypeFor([]api.ScanCategory{c}); got != evidence.GateTypeSecurity {
			t.Fatalf("evidenceTypeFor([%q]) = %q, want %q", c, got, evidence.GateTypeSecurity)
		}
	}
	for _, c := range verifyCategories {
		if got := evidenceTypeFor([]api.ScanCategory{c}); got != evidence.GateTypeVerify {
			t.Fatalf("evidenceTypeFor([%q]) = %q, want %q", c, got, evidence.GateTypeVerify)
		}
	}
	// Mixed security + verify categories classify as security evidence.
	if got := evidenceTypeFor([]api.ScanCategory{api.ScanCategoryLint, api.ScanCategorySAST}); got != evidence.GateTypeSecurity {
		t.Fatalf("evidenceTypeFor([lint, sast]) = %q, want %q", got, evidence.GateTypeSecurity)
	}
}
