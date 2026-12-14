package commandsurface_test

import (
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/commandsurface/commandsurfacetest"
	"github.com/lycaon/lycaon/internal/oarcopy"
	"github.com/lycaon/lycaon/internal/toolcommand"
)

func TestReservedFunctionNameDiagnosticAndMalformedDistinction(t *testing.T) {
	t.Run("valid syntax with reserved native name reports typed reason, name, and span", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			source   string
			wantName string
			wantLine int
			wantCol  int
		}{
			{"edit at start", "edit() { printf '%s\n' \"$1\"; }", "edit", 1, 1},
			{"rg on second line", "printf ok\n  rg() { :; }", "rg", 2, 3},
			{"sed reserved", "sed() { :; }", "sed", 1, 1},
			{"source reserved", "source() { :; }", "source", 1, 1},
		} {
			t.Run(tc.name, func(t *testing.T) {
				_, err := commandsurfacetest.Admit(t, []byte(tc.source), commandsurface.ParseOptions{})
				var diag *commandsurface.SyntaxDiagnostic
				if !errors.As(err, &diag) {
					t.Fatalf("expected SyntaxDiagnostic, got %T (%v)", err, err)
				}
				if diag.Code != "COMMAND_SYNTAX_UNSUPPORTED" {
					t.Fatalf("Code = %q, want COMMAND_SYNTAX_UNSUPPORTED", diag.Code)
				}
				if diag.Parser == nil || diag.Parser.Kind != "reserved_function_name" || diag.Parser.Found != tc.wantName {
					t.Fatalf("Parser = %+v, want kind=reserved_function_name found=%q", diag.Parser, tc.wantName)
				}
				if diag.Span.Line != tc.wantLine || diag.Span.Column != tc.wantCol {
					t.Fatalf("Span = %+v, want %d:%d", diag.Span, tc.wantLine, tc.wantCol)
				}
				reject := toolcommand.ProgramSyntaxObservation("command", err)
				if reject == nil || reject.Code != "COMMAND_SYNTAX_UNSUPPORTED" {
					t.Fatalf("ProgramSyntaxObservation = %+v", reject)
				}
				if reject.Data["parser_kind"] != "reserved_function_name" || reject.Data["parser_found"] != tc.wantName {
					t.Fatalf("rejection data = %+v", reject.Data)
				}
				if reject.Data["source_line"] != tc.wantLine || reject.Data["source_column"] != tc.wantCol {
					t.Fatalf("rejection span = %+v", reject.Data)
				}
				facts := oarcopy.FactsFromData(reject.Data)
				if facts["paintedwolf.parser_reserved_function_name"] != true {
					t.Fatalf("published facts missing parser_reserved_function_name=true: %+v", facts)
				}
			})
		}
	})

	t.Run("malformed function syntax stays unsupported_form distinct from reserved_function_name", func(t *testing.T) {
		for _, source := range []string{
			"function edit { :; }",
			"function my_helper() { :; }",
			"my_helper() ( : )",
			"edit() ( : )",
		} {
			t.Run(source, func(t *testing.T) {
				_, err := commandsurfacetest.Admit(t, []byte(source), commandsurface.ParseOptions{})
				var diag *commandsurface.SyntaxDiagnostic
				if !errors.As(err, &diag) {
					t.Fatalf("expected SyntaxDiagnostic, got %T (%v)", err, err)
				}
				if diag.Code != "COMMAND_SYNTAX_UNSUPPORTED" {
					t.Fatalf("Code = %q, want COMMAND_SYNTAX_UNSUPPORTED", diag.Code)
				}
				if diag.Parser == nil || diag.Parser.Kind != "unsupported_form" || diag.Parser.Found != "" {
					t.Fatalf("Parser = %+v, want kind=unsupported_form found=\"\"", diag.Parser)
				}
				reject := toolcommand.ProgramSyntaxObservation("command", err)
				facts := oarcopy.FactsFromData(reject.Data)
				if facts["paintedwolf.parser_reserved_function_name"] != false {
					t.Fatalf("malformed syntax must not set parser_reserved_function_name: %+v", facts)
				}
			})
		}
	})
}
