package policycodetest

import (
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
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
