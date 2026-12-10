package main

import (
	"testing"

	"github.com/lycaon/lycaon/pkg/api"
)

// The CLI reads the file and the field from their typed members, so a field
// that itself contains ": " is never split into a path.
func TestWorkflowDiagnosticKeepsTypedPathAndField(t *testing.T) {
	for _, path := range []string{"", "workflows/plan.yaml"} {
		for _, field := range []string{"", "plan@1: phases[build].gates[0]"} {
			d := api.ComposeValidationError{Path: path, Field: field, Code: "load_error"}
			got := toCLIDiags([]api.ComposeValidationError{d})[0]
			if got.Path != path || got.Field != field {
				t.Fatalf("path %q field %q became path %q field %q", path, field, got.Path, got.Field)
			}
			want := path
			if path != "" && field != "" {
				want = path + ": " + field
			} else if field != "" {
				want = field
			}
			if loc := diagLocation(d); loc != want {
				t.Fatalf("path %q field %q located as %q", path, field, loc)
			}
		}
	}
}
