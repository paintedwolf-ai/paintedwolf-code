package policycodetest

import (
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/policycode/internal/codevalue"
	"github.com/lycaon/lycaon/pkg/api"
)

// Resolve resolves a stock policy code a test reads from a catalog or
// fixture identifier, failing the test when the catalog does not declare it.
func Resolve(t testing.TB, id string) policycode.Code {
	t.Helper()
	code, ok := policycode.Resolve(id)
	if !ok {
		t.Fatalf("policy code %q is not declared", id)
	}
	return code
}

// Declare returns the code of a policy row the test declares on its own data,
// such as a fixture rule outside the stock catalogs. Like an installed pack's
// row with no category, it has normal visibility. A stock identifier fails the
// test: the test names the stock code instead.
func Declare(t testing.TB, id string) policycode.Code {
	t.Helper()
	if _, ok := policycode.Resolve(id); ok {
		t.Fatalf("policy code %q is a stock code; name it instead of declaring it", id)
	}
	return policycode.New(id, api.ToolResultUiVisibilityNormal, codevalue.Key{})
}
