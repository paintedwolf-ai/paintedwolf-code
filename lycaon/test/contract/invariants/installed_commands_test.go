package invariants_test

import (
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/failclosed"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
)

func TestInstalledCommandsHaveOneReading(t *testing.T) {
	t.Parallel()
	rule := invariantstest.Rule(t, failclosed.Family, "installed-commands-have-one-reading")
	const imports = "import (\n\"github.com/lycaon/lycaon/internal/commandprogram\"\n\"github.com/lycaon/lycaon/internal/commandprogram/programtext\"\n\"github.com/lycaon/lycaon/internal/toolcontract\"\n)\n" +
		"var _, _ = commandprogram.ResolveCommand, programtext.InstalledCommands\n"
	tree := func(ruleBody, other string) map[string]string {
		return map[string]string{
			"lycaon/internal/toolcontract/stage.go":  "package toolcontract\ntype ExecutionStage struct { Argv []string; CommandLine string }\n",
			"lycaon/internal/commandprogram/read.go": "package commandprogram\nfunc ResolveCommand(argv []string) (string, bool) { return argv[0], true }\n",
			"lycaon/internal/commandprogram/programtext/read.go": "package programtext\nimport \"github.com/lycaon/lycaon/internal/commandprogram\"\n" +
				"func InstalledCommands(argv []string) []string { name, _ := commandprogram.ResolveCommand(argv); return []string{name} }\n",
			"lycaon/internal/settings/rules.go": "package settings\n" + imports +
				"type ApprovalRule struct{ Pattern string }\n" +
				"func known(stage toolcontract.ExecutionStage) []string { return programtext.InstalledCommands(stage.Argv) }\n" +
				"func names(stage toolcontract.ExecutionStage) []string {\n" + ruleBody + "\n}\n",
			"lycaon/internal/toolexecution/launch.go": "package toolexecution\n" + imports +
				"func launch(stage toolcontract.ExecutionStage) string {\n" + other + "\n}\n",
		}
	}
	const one, starts = "return programtext.InstalledCommands((stage.Argv))", "return stage.Argv[0]"
	for name, tc := range map[string]struct {
		files map[string]string
		want  invariantstest.Outcome
		count int
	}{
		"the one reading":           {tree(one, starts), invariantstest.Passes, 0},
		"a statement's own reading": {tree(one, "name, _ := commandprogram.ResolveCommand([]string{\"export\"}); _ = stage.CommandLine; return name"), invariantstest.Passes, 0},
		"a rule on the first word":  {tree("return stage.Argv[:1]", starts), invariantstest.Violates, 1},
		"a rule on the host's reading": {
			tree("name, _ := commandprogram.ResolveCommand(stage.Argv); return []string{name}", starts), invariantstest.Violates, 2,
		},
		"a second reading elsewhere": {
			tree(one, "name, _ := commandprogram.ResolveCommand(stage.Argv); return name"), invariantstest.Violates, 1,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			result := invariants.Evaluate(invariantstest.Fixture(t, tc.files), rule)
			invariantstest.Expect(t, result, tc.want, tc.count)
			if name == "a rule on the first word" {
				invariantstest.ExpectSite(t, result.Violations, "lycaon/internal/settings/rules.go", 11, 8, invariants.ID{Call: "check", Finding: "violation", Key: "internal/settings/rules.go:names"})
			}
		})
	}
}
