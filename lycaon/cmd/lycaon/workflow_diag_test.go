package main

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/pkg/api"
)

// The CLI reads the file and the field from their typed members, so a field
// that itself contains ": " is never split into a path.
func TestWorkflowDiagnosticKeepsTypedPathAndField(t *testing.T) {
	for _, path := range []string{"", "workflows/plan.yaml"} {
		for _, field := range []string{"", "plan@1: phases[build].gates[0]"} {
			d := api.ComposeValidationError{
				Path: path, Field: field, Code: "load_error",
				Message: "invalid gate", Replacement: "stage_result",
			}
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
			var text strings.Builder
			printHumanDiag(&text, d)
			for _, detail := range []string{want, d.Code, d.Message, d.Replacement} {
				if !strings.Contains(text.String(), detail) {
					t.Fatalf("diagnostic %q lost %q", text.String(), detail)
				}
			}
			if got.Code != d.Code || got.Message != d.Message || got.Replacement != d.Replacement {
				t.Fatalf("structured diagnostic lost details: %+v", got)
			}
		}
	}
}

func TestParseValidateFlagsRejectsRemovedStrictMerchandisingAndUnknownFlags(t *testing.T) {
	for _, flag := range []string{"--strict-merchandising", "--bogus-flag"} {
		if _, err := parseValidateFlags([]string{flag}); err == nil || !strings.Contains(err.Error(), "unknown flag") {
			t.Fatalf("parseValidateFlags(%q) = %v, want unknown flag error", flag, err)
		}
	}
	flags, err := parseValidateFlags([]string{"--bundled", "--json", "--project", "/tmp/proj", "workflows/a.yaml"})
	if err != nil {
		t.Fatalf("parseValidateFlags valid args: %v", err)
	}
	if !flags.bundled || !flags.jsonOut || flags.projectDir != "/tmp/proj" || len(flags.paths) != 1 || flags.paths[0] != "workflows/a.yaml" {
		t.Fatalf("unexpected parsed flags: %+v", flags)
	}
}
