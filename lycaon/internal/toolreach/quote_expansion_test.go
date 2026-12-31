package toolreach_test

import (
	"context"
	"io"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/commandsurface/commandsurfacetest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolreach"
)

type unexpectedSubstitution struct{ t *testing.T }

func (u unexpectedSubstitution) Substitute(_ context.Context, _ commandprogram.ExpansionScope, req commandprogram.SubstitutionRequest, _ io.Writer) (toolcontract.ProducerResult, error) {
	u.t.Fatalf("unexpected command substitution during literal expansion: %+v", req)
	return toolcontract.ProducerResult{}, nil
}

// Host quoting must survive real program parsing and word expansion as the
// exact literal argv, keeping expansions and apostrophes from turning into syntax.
func TestQuoteProgramKeepsValuesLiteral(t *testing.T) {
	limits, err := toolcontract.CatalogProgramMemoryLimits()
	testutil.FailErr(t, "CatalogProgramMemoryLimits", err)
	memory, err := toolcontract.NewProgramMemory(limits)
	testutil.FailErr(t, "NewProgramMemory", err)
	scope, err := commandprogram.NewVariables(t.Context(), memory, "form-tool-test", []string{"A=EXPANDED"}, nil)
	testutil.FailErr(t, "NewVariables", err)
	expander, err := commandprogram.NewWordExpander(commandprogram.ExpanderPorts{
		Substitutions: unexpectedSubstitution{t: t},
		Files:         commandsurface.OSGlobFiles{},
		Memory:        memory,
	})
	testutil.FailErr(t, "NewWordExpander", err)

	cases := []struct {
		name string
		argv []string
	}{
		{
			name: "dollar and apostrophes together",
			argv: []string{"code-rewrite", "--pattern", "f($A, 'x')"},
		},
		{
			name: "adjacent apostrophes, quotes, expansions, and whitespace",
			argv: []string{"code-rewrite", "--pattern", "'", "--rewrite", "''$A'' \"it's\" $(id) `pwd` a'b''c"},
		},
		{
			name: "empty and glob-like operands",
			argv: []string{"code-rewrite", "--pattern", "", "--rewrite", "*.go {a,b} @file"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			program := toolreach.QuoteProgram(tc.argv)
			admitted, err := commandsurfacetest.Admit(t, []byte(program), commandsurface.ParseOptions{})
			testutil.FailErr(t, "Admit", err)
			snap := admitted.View(t)
			if len(snap.Statements) != 1 {
				t.Fatalf("statement count = %d, want 1 for %q", len(snap.Statements), program)
			}
			simple, ok := snap.Statements[0].Command.(commandsurface.SimpleCommand)
			if !ok {
				t.Fatalf("statement command = %T, want SimpleCommand for %q", snap.Statements[0].Command, program)
			}
			var got []string
			for _, word := range simple.Words {
				fields, err := expander.ExpandFields(t.Context(), scope, word)
				testutil.FailErr(t, "ExpandFields", err)
				for _, f := range fields {
					got = append(got, f.Value)
				}
			}
			if !slices.Equal(got, tc.argv) {
				t.Fatalf("parsed argv = %q, want %q (program: %s)", got, tc.argv, program)
			}
		})
	}
}
