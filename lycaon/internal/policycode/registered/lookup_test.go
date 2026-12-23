package registered_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/hintregistry"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/policycode/registered"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// Every row of the effective registry resolves to a code carrying the row's
// visibility; an identifier with no row does not resolve.
func TestLookupResolvesEveryEffectiveRow(t *testing.T) {
	entries, err := hintregistry.ListEffective()
	testutil.FailErr(t, "hintregistry.ListEffective failed", err)
	for _, entry := range entries {
		id, props := entry.Code, entry.Properties
		code, ok := registered.Lookup(id)
		if !ok || code.String() != id || code.UIVisibility() != props.UIVisibility {
			t.Errorf("%s = %+v, %v; row declares %q", id, code, ok, props.UIVisibility)
		}
	}
	if code, ok := registered.Lookup(policycode.ApprovalDenied.String()); !ok || code != policycode.ApprovalDenied {
		t.Errorf("approval outcome = %+v, %v", code, ok)
	}
	if _, ok := registered.Lookup("NOT_A_DECLARED_CODE"); ok {
		t.Error("an undeclared code resolved")
	}
}

// A code only one catalog declares resolves among that catalog's rows, with
// the row's visibility, and not in a catalog without the row.
func TestInResolvesTheCatalogsOwnRows(t *testing.T) {
	row := hintregistry.Entry{Code: "ACME_HOUSE_DENIED", Properties: hintregistry.Properties{UIVisibility: api.ToolResultUiVisibilityBenign}}
	code, ok := registered.In([]hintregistry.Entry{row}, " "+row.Code+" ")
	if !ok || code.String() != row.Code || code.UIVisibility() != row.Properties.UIVisibility {
		t.Fatalf("catalog row = %+v, %v", code, ok)
	}
	if _, ok := registered.Lookup(row.Code); ok {
		t.Fatal("a row the device catalog lacks resolved there")
	}
	if code, ok := registered.In(nil, policycode.ApprovalDenied.String()); !ok || code != policycode.ApprovalDenied {
		t.Fatalf("stock code outside the rows = %+v, %v", code, ok)
	}
}
