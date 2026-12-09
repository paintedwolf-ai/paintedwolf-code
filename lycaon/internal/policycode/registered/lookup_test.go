package registered_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/hintregistry"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/policycode/registered"
)

// Every row of the effective registry resolves to a code carrying the row's
// visibility; an identifier with no row does not resolve.
func TestLookupResolvesEveryEffectiveRow(t *testing.T) {
	all, err := hintregistry.EffectiveProperties()
	if err != nil {
		t.Fatal(err)
	}
	for id, props := range all {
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
