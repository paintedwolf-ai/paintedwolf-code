package invariants_test

import (
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/forbiddencalls"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
)

func TestCommandDoors(t *testing.T) {
	t.Parallel()

	launchRule := invariantstest.Rule(t, forbiddencalls.Family, "command-external-starts-through-launch-door")
	launchRule.Exempt = launchRule.Exempt[:1]
	launchClean := map[string]string{
		"lycaon/internal/exec/launch.go": `package exec
func StartAnotherWay() {}
`,
		"lycaon/internal/exec/pipeline.go": "package exec\n\nfunc StartPipelineAsync() {}\n",
		"lycaon/internal/tools/native/command/program_external.go": "package command\n\n" +
			"import lycexec \"github.com/lycaon/lycaon/internal/exec\"\n\n" +
			"type ExternalStages struct{}\n\n" +
			"func (ExternalStages) Launch() { lycexec.StartPipelineAsync() }\n",
	}

	readRule := invariantstest.Rule(t, forbiddencalls.Family, "command-read-credit-through-delivery-bridge")
	readClean := map[string]string{
		"lycaon/internal/tools/editor_documents.go":        "package tools\n\ntype EditorDocuments interface {\n\tRememberAgentRead()\n\tRememberAgentReadSpans()\n\tRememberAgentReadBytes()\n}\n",
		"lycaon/internal/tools/command_source_delivery.go": "package tools\n\nfunc RememberCommandSourceDelivery(d EditorDocuments) { d.RememberAgentRead() }\n",
		"lycaon/internal/commandprogram/eval.go":           "package commandprogram\n\nfunc Eval() {}\n",
		"lycaon/internal/tools/native/command/delivery.go": "package command\n\nimport \"github.com/lycaon/lycaon/internal/tools\"\n\n" +
			"func deliver(d tools.EditorDocuments) { tools.RememberCommandSourceDelivery(d) }\n",
	}

	cases := []struct {
		name      string
		rule      invariants.Invariant
		files     map[string]string
		want      invariantstest.Outcome
		wantCount int
	}{
		{
			name:  "launch through the door",
			rule:  launchRule,
			files: launchClean,
			want:  invariantstest.Passes,
		},
		{
			name: "launch beside the door",
			rule: launchRule,
			files: invariantstest.With(launchClean, map[string]string{
				"lycaon/internal/tools/native/command/bypass.go": "package command\n\n" +
					"import lycexec \"github.com/lycaon/lycaon/internal/exec\"\n\n" +
					"func secondDispatch() { lycexec.StartAnotherWay() }\n",
			}),
			want:      invariantstest.Violates,
			wantCount: 1,
		},
		{
			name:  "delivery helper",
			rule:  readRule,
			files: readClean,
			want:  invariantstest.Passes,
		},
		{
			name: "methods of another type",
			rule: readRule,
			files: invariantstest.With(readClean, map[string]string{
				"lycaon/internal/commandprogram/eval.go": "package commandprogram\n\n" +
					"type localTracker struct{}\n\n" +
					"func (localTracker) RememberAgentRead() {}\n" +
					"func (localTracker) RememberAgentReadSpans() {}\n\n" +
					"func Eval(t localTracker) { t.RememberAgentRead(); t.RememberAgentReadSpans() }\n",
			}),
			want: invariantstest.Passes,
		},
		{
			name: "credit in the command runtime",
			rule: readRule,
			files: invariantstest.With(readClean, map[string]string{
				"lycaon/internal/tools/native/command/delivery.go": "package command\n\nimport \"github.com/lycaon/lycaon/internal/tools\"\n\n" +
					"func deliver(d tools.EditorDocuments) { d.RememberAgentRead() }\n",
			}),
			want:      invariantstest.Violates,
			wantCount: 1,
		},
		{
			name: "credit in the evaluator",
			rule: readRule,
			files: invariantstest.With(readClean, map[string]string{
				"lycaon/internal/commandprogram/eval.go": "package commandprogram\n\nimport \"github.com/lycaon/lycaon/internal/tools\"\n\n" +
					"func Eval(d tools.EditorDocuments) { d.RememberAgentReadSpans(); d.RememberAgentReadBytes() }\n",
			}),
			want:      invariantstest.Violates,
			wantCount: 2,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			result := invariants.Evaluate(invariantstest.Fixture(t, tc.files), tc.rule)
			invariantstest.Expect(t, result, tc.want, tc.wantCount)
			switch tc.name {
			case "launch beside the door":
				const file = "internal/tools/native/command/bypass.go"
				invariantstest.ExpectSite(t, result.Violations, "lycaon/"+file, 5, 33, invariants.ID{Call: "check", Finding: "violation", Key: file + ":secondDispatch"})
			case "credit in the command runtime":
				const file = "internal/tools/native/command/delivery.go"
				invariantstest.ExpectSite(t, result.Violations, "lycaon/"+file, 5, 43, invariants.ID{Call: "check", Finding: "violation", Key: file + ":deliver"})
			}
		})
	}
}

func TestCommandFilePorts(t *testing.T) {
	t.Parallel()
	rule := invariantstest.Rule(t, forbiddencalls.Family, "command-files-belong-to-the-directory-frame")
	const file = "internal/commandprogram/ports.go"
	const declarations = `package commandprogram
type Glob interface{ ListDir(string) []string }
type Source interface{ Capture(string) error }
type FileIO struct{ Scripts Source }
type FrameFiles struct{ FileIO; Globs Glob }
type Dispatch interface{ Files() FrameFiles }
type Alias = Glob
type Wrapper struct{ Source }
type Unrelated interface{ Capture(int) error }
type EvaluationPorts struct {
	Dispatch Dispatch
	Other Unrelated
`
	for _, tc := range []struct {
		field string
		want  invariantstest.Outcome
		n     int
	}{
		{"", invariantstest.Passes, 0},
		{"Root Alias", invariantstest.Violates, 1},
		{"Root *Wrapper", invariantstest.Violates, 1},
		{"Root FrameFiles", invariantstest.Violates, 1},
	} {
		files := map[string]string{"lycaon/" + file: declarations + tc.field + "\n}\n"}
		result := invariants.Evaluate(invariantstest.Fixture(t, files), rule)
		invariantstest.Expect(t, result, tc.want, tc.n)
		if tc.want == invariantstest.Violates {
			invariantstest.ExpectSite(t, result.Violations, "lycaon/"+file, 13, 1, invariants.ID{Call: "check", Finding: "violation", Key: "EvaluationPorts.Root"})
		}
	}
}
