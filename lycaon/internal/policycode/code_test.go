package policycode_test

import (
	"encoding/json"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// A code round-trips through its text form; decoding accepts only a declared
// code; the zero code is an ordinary result.
func TestCodeTextFormAcceptsOnlyDeclaredCodes(t *testing.T) {
	raw, err := json.Marshal(struct{ Code policycode.Code }{policycode.ToolArgsInvalid})
	testutil.FailErr(t, "json.Marshal failed", err)
	var back struct{ Code policycode.Code }
	if err := json.Unmarshal(raw, &back); err != nil || back.Code != policycode.ToolArgsInvalid {
		t.Fatalf("round trip = %+v, %v", back, err)
	}
	if err := json.Unmarshal([]byte(`{"Code":"NOT_A_DECLARED_CODE"}`), &back); err == nil {
		t.Fatal("an undeclared code decoded")
	}
	if err := json.Unmarshal([]byte(`{"Code":""}`), &back); err != nil || !back.Code.IsZero() {
		t.Fatalf("empty code = %+v, %v", back, err)
	}
	if got := (policycode.Code{}).UIVisibility(); got != api.ToolResultUiVisibilityNormal {
		t.Errorf("zero code visibility = %q", got)
	}
	if code, ok := policycode.Resolve(policycode.ToolArgsInvalid.String()); !ok || code.UIVisibility() != policycode.ToolArgsInvalid.UIVisibility() {
		t.Errorf("lookup = %+v, %v", code, ok)
	}
}
