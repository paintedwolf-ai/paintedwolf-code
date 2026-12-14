package commandprogram

import (
	"errors"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

func TestCatalogBinderPythonOperandBoundary(t *testing.T) {
	t.Parallel()
	// Interpreter grammar is exercised through an explicit declaration.
	spec := toolcontract.CommandSpecification{
		Name:          "python",
		Aliases:       []string{"python3"},
		OptionGrammar: toolcontract.OptionGrammarInterpreter,
		Forms: []toolcontract.OptionForm{
			{Spellings: []string{"-u"}},
			{Spellings: []string{"-B"}},
			{Spellings: []string{"-c"}, Arity: 1, ValueRole: "code", TerminatesOptions: true},
			{Spellings: []string{"-m"}, Arity: 1, ValueRole: "module", TerminatesOptions: true},
		},
	}

	cases := []struct {
		name         string
		argv         []string
		wantOperands []string
	}{
		{
			name:         "dash c forwards trailing flags verbatim",
			argv:         []string{"python3", "-u", "-c", "import sys; print(sys.argv)", "--unknown-flag", "-x", "1"},
			wantOperands: []string{"--unknown-flag", "-x", "1"},
		},
		{
			name:         "dash m pip list format json",
			argv:         []string{"python3", "-m", "pip", "list", "--format=json"},
			wantOperands: []string{"list", "--format=json"},
		},
		{
			name:         "dash m pytest with flags",
			argv:         []string{"python", "-B", "-m", "pytest", "-q", "--tb=short", "tests/test_a.py"},
			wantOperands: []string{"-q", "--tb=short", "tests/test_a.py"},
		},
		{
			name:         "script path ends option parsing",
			argv:         []string{"python3", "scripts/run.py", "--foo", "-m", "bar"},
			wantOperands: []string{"scripts/run.py", "--foo", "-m", "bar"},
		},
		{
			name:         "stdin marker ends option parsing",
			argv:         []string{"python3", "-", "--arg", "val"},
			wantOperands: []string{"-", "--arg", "val"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			bound, err := (CatalogBinder{}).Bind(spec, argvFields(tc.argv...))
			if err != nil {
				t.Fatalf("Bind(%v): %v", tc.argv, err)
			}
			got := bound.Operands().Values()
			if !slices.Equal(got, tc.wantOperands) {
				t.Fatalf("operands = %v, want %v", got, tc.wantOperands)
			}
		})
	}

	_, err := (CatalogBinder{}).Bind(spec, argvFields("python3", "--not-a-version-1-option"))
	var argvErr *ArgvError
	if !errors.As(err, &argvErr) || argvErr.Code.String() != policycode.CommandOptionUnsupported.String() {
		t.Fatalf("unsupported interpreter option returned %v", err)
	}
}

func TestCatalogBinderManagedPythonOperands(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		argv       []string
		want       []string
		endOptions bool
	}{
		{
			argv: []string{"pytest", "-q", "tests/test_a.py::test_a", "--tb=short"},
			want: []string{"-q[]", "=tests/test_a.py::test_a", "--tb[short]"},
		},
		{
			argv:       []string{"markdown-it", "-v", "--", "--literal.md"},
			want:       []string{"-v[]", "=--literal.md"},
			endOptions: true,
		},
	} {
		spec := catalogCommand(t, tc.argv[0])
		bound, err := (CatalogBinder{}).Bind(spec, argvFields(tc.argv...))
		if err != nil {
			t.Fatalf("Bind(%v): %v", tc.argv, err)
		}
		if got := boundShape(bound); !slices.Equal(got, tc.want) || bound.EndOfOptions != tc.endOptions {
			t.Fatalf("Bind(%v) = %v with end of options %t, want %v with %t", tc.argv, got, bound.EndOfOptions, tc.want, tc.endOptions)
		}
	}
}
