package commandprogram

import (
	"errors"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/toolcontract"
)

func TestCatalogBinderPythonOperandBoundary(t *testing.T) {
	t.Parallel()
	// Interpreter grammar is exercised through an explicit declaration.
	spec := toolcontract.CommandSpecification{
		Name:    "python",
		Aliases: []string{"python3"},
		Forms: []toolcontract.OptionForm{
			{Spellings: []string{"-u"}},
			{Spellings: []string{"-B"}},
			{Spellings: []string{"-c"}, Arity: 1, ValueRole: "code"},
			{Spellings: []string{"-m"}, Arity: 1, ValueRole: "module"},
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
	if !errors.As(err, &argvErr) || argvErr.Code != argvOptionUnsupported {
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

func TestBindPythonArgvShortFlagClustering(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name        string
		argv        []string
		wantMode    string
		wantCode    string
		wantModule  string
		wantScript  string
		wantFlags   []string
		wantArgs    []string
		wantUnsupp  bool
		wantOptName string
	}{
		{
			name:      "next-word -uc code",
			argv:      []string{"python3", "-uc", "print(42)", "--flag", "-O"},
			wantMode:  "code",
			wantCode:  "print(42)",
			wantFlags: []string{"-u"},
			wantArgs:  []string{"--flag", "-O"},
		},
		{
			name:      "attached -uc code",
			argv:      []string{"python3", "-ucprint(42)", "--arg"},
			wantMode:  "code",
			wantCode:  "print(42)",
			wantFlags: []string{"-u"},
			wantArgs:  []string{"--arg"},
		},
		{
			name:       "attached -Im module",
			argv:       []string{"python3", "-Imthis", "--flag", "-c", "ignored"},
			wantMode:   "module",
			wantModule: "this",
			wantFlags:  []string{"-I"},
			wantArgs:   []string{"--flag", "-c", "ignored"},
		},
		{
			name:       "next-word -Im module",
			argv:       []string{"python3", "-Im", "this", "--flag"},
			wantMode:   "module",
			wantModule: "this",
			wantFlags:  []string{"-I"},
			wantArgs:   []string{"--flag"},
		},
		{
			name:        "attached -uW with script boundary",
			argv:        []string{"python3", "-uWignore", "script.py", "--flag", "-c", "foo"},
			wantMode:    "script",
			wantScript:  "script.py",
			wantFlags:   []string{"-u"},
			wantArgs:    []string{"--flag", "-c", "foo"},
			wantUnsupp:  true,
			wantOptName: "-W",
		},
		{
			name:        "next-word -uW with script boundary",
			argv:        []string{"python3", "-uW", "ignore", "script.py", "--flag"},
			wantMode:    "script",
			wantScript:  "script.py",
			wantFlags:   []string{"-u"},
			wantArgs:    []string{"--flag"},
			wantUnsupp:  true,
			wantOptName: "-W",
		},
		{
			name:        "attached -uX with script boundary",
			argv:        []string{"python3", "-uXutf8", "script.py", "-O"},
			wantMode:    "script",
			wantScript:  "script.py",
			wantFlags:   []string{"-u"},
			wantArgs:    []string{"-O"},
			wantUnsupp:  true,
			wantOptName: "-X",
		},
		{
			name:        "next-word -uX before -c",
			argv:        []string{"python3", "-uX", "utf8", "-c", "print(1)"},
			wantMode:    "code",
			wantCode:    "print(1)",
			wantFlags:   []string{"-u"},
			wantUnsupp:  true,
			wantOptName: "-X",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := BindPythonArgv(tc.argv)
			if err != nil {
				t.Fatalf("BindPythonArgv(%v): %v", tc.argv, err)
			}
			if string(got.Mode) != tc.wantMode || got.Code != tc.wantCode || got.Module != tc.wantModule || got.Script != tc.wantScript {
				t.Fatalf("BindPythonArgv(%v) = %+v", tc.argv, got)
			}
			if !slices.Equal(got.InterpreterFlags, tc.wantFlags) || !slices.Equal(got.Args, tc.wantArgs) {
				t.Fatalf("flags/args mismatch: got flags=%v args=%v, want flags=%v args=%v", got.InterpreterFlags, got.Args, tc.wantFlags, tc.wantArgs)
			}
			if got.HasUnsupportedBundledOption != tc.wantUnsupp || got.UnsupportedOption != tc.wantOptName {
				t.Fatalf("unsupported mismatch: got (%v,%q), want (%v,%q)", got.HasUnsupportedBundledOption, got.UnsupportedOption, tc.wantUnsupp, tc.wantOptName)
			}
		})
	}
}
