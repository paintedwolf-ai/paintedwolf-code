package conformance_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

type pythonForm struct {
	command string
	argv    []string
	key     string
	value   []string
}

var pythonConformanceForms = []pythonForm{
	{command: "python", argv: []string{"python", "-c", "print(1)"}, key: "-c", value: []string{"print(1)"}},
	{command: "python", argv: []string{"python3", "-m", "json.tool"}, key: "-m", value: []string{"json.tool"}},
	{command: "python", argv: []string{"python3", "-u"}, key: "-u"},
	{command: "python", argv: []string{"python3", "-B"}, key: "-B"},
	{command: "python", argv: []string{"python3", "-W", "ignore"}, key: "-W", value: []string{"ignore"}},
	{command: "python", argv: []string{"python3", "-X", "utf8"}, key: "-X", value: []string{"utf8"}},
	{command: "python", argv: []string{"python3", "--version"}, key: "-V"},
	{command: "python", argv: []string{"python3", "--help"}, key: "-h"},
	{command: "pytest", argv: []string{"pytest", "-q"}, key: "-q"},
	{command: "pytest", argv: []string{"pytest", "-v"}, key: "-v"},
	{command: "pytest", argv: []string{"pytest", "-x"}, key: "-x"},
	{command: "pytest", argv: []string{"pytest", "-s"}, key: "-s"},
	{command: "pytest", argv: []string{"pytest", "-k", "test_smoke"}, key: "-k", value: []string{"test_smoke"}},
	{command: "pytest", argv: []string{"pytest", "--tb=short"}, key: "--tb", value: []string{"short"}},
	{command: "markdown-it", argv: []string{"markdown-it", "--help"}, key: "-h"},
	{command: "markdown-it", argv: []string{"markdown-it", "--version"}, key: "-v"},
}

// Verify the shell-to-runtime argv contract without depending on a host Python
// installation. The installed Portable Python tests exercise the bundled runner.
func coverPythonForms(t *testing.T, commands []toolcontract.CommandSpecification, coveredCommands, coveredForms map[string]bool) {
	t.Helper()
	for _, example := range pythonConformanceForms {
		i := slices.IndexFunc(commands, func(command toolcontract.CommandSpecification) bool {
			return command.Name == example.command
		})
		if i < 0 {
			t.Fatalf("Python conformance command %q is absent", example.command)
		}
		fields := make(commandprogram.Fields, len(example.argv))
		for i, value := range example.argv {
			fields[i] = commandprogram.Field{Value: value}
		}
		bound, err := (commandprogram.CatalogBinder{}).Bind(commands[i], fields)
		testutil.FailErr(t, "bind Python conformance form", err)
		option, found := bound.Last(example.key)
		spelling, _, _ := strings.Cut(example.argv[1], "=")
		if !found || option.Spelling != spelling ||
			!slices.Equal(option.Values.Values(), example.value) || len(bound.Operands()) != 0 {
			t.Fatalf("Bind(%q) = %+v, want option %q with values %q and no operands",
				example.argv, bound, example.key, example.value)
		}
		coveredCommands[example.argv[0]] = true
		coveredForms[example.command+":"+example.key] = true
	}
}
