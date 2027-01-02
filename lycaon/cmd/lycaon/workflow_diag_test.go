package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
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

func TestWorkflowCommandNamesWhatWasMistyped(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{nil, "usage: pw workflow validate"},
		{[]string{"validat"}, `unknown workflow command "validat"`},
		{[]string{"validate", "--strict-merchandising"}, `unknown flag "--strict-merchandising"`},
	} {
		if err := runWorkflow(t.Context(), tc.args); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("pw workflow %v = %v, want %q", tc.args, err, tc.want)
		}
	}
}

// A script reads the exit code and stdout; a person reads the file and the
// reason on stderr.
func TestWorkflowValidateReportsABrokenFile(t *testing.T) {
	project := t.TempDir()
	broken := filepath.Join(project, "broken.yaml")
	testutil.FailErr(t, "write broken workflow", os.WriteFile(broken, []byte("id: [\nunclosed"), 0o600))

	var stdout, stderr bytes.Buffer
	exitCode, err := executeWorkflowValidate(t.Context(), []string{"--project", project, broken}, &stdout, &stderr)
	testutil.FailErr(t, "validate broken workflow", err)
	if exitCode != 1 || stdout.String() != "workflow validate: 1 error(s), 0 warning(s)\n" {
		t.Fatalf("exit %d, stdout %q", exitCode, stdout.String())
	}
	if !strings.Contains(stderr.String(), broken) || !strings.Contains(stderr.String(), "load_error") {
		t.Fatalf("stderr does not name the file and its error: %q", stderr.String())
	}

	stdout.Reset()
	stderr.Reset()
	exitCode, err = executeWorkflowValidate(t.Context(), []string{"--json", "--project", project, broken}, &stdout, &stderr)
	testutil.FailErr(t, "validate broken workflow as JSON", err)
	var result cliValidateResult
	testutil.FailErr(t, "decode validation JSON", json.Unmarshal(stdout.Bytes(), &result))
	if exitCode != 1 || stderr.Len() != 0 || len(result.Errors) != 1 || result.Errors[0].Path != broken || result.Errors[0].Code != "load_error" {
		t.Fatalf("exit %d, stderr %q, result %+v", exitCode, stderr.String(), result)
	}
}
