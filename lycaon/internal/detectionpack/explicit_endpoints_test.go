package detectionpack

import "testing"

// Only the bundled action semantics declare explicit endpoints, and they must.
func TestExplicitEndpointsAreDeclaredByTheBundledFileOnly(t *testing.T) {
	declaring := []byte("version: 1\nexplicit_endpoints:\n  environment: [{programs: [service], variable: SERVICE_ENDPOINT}]\nmappings: []\n")
	silent := []byte("version: 1\nmappings: []\n")
	for _, test := range []struct {
		source string
		data   []byte
		ok     bool
	}{
		{"bundled", declaring, true},
		{"bundled", silent, false},
		{"device", declaring, false},
		{"device", silent, true},
	} {
		_, endpoints, err := parseActionSemantics(test.data, test.source)
		if (err == nil) != test.ok {
			t.Errorf("%s %q: err = %v, want accepted %v", test.source, test.data, err, test.ok)
		}
		if err == nil && test.source == "bundled" && len(endpoints.Environment) != 1 {
			t.Errorf("bundled endpoints = %+v", endpoints)
		}
	}
	if declared := loadExplicitEndpoints(); len(declared.Options) == 0 || len(declared.ArgumentPaths) == 0 || len(declared.Environment) == 0 {
		t.Fatalf("shipped explicit endpoints = %+v", declared)
	}
}
