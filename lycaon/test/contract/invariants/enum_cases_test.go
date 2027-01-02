package invariants_test

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/enumclosure"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
)

func TestEnumClosure(t *testing.T) {
	const api = "pkg/api/promotion.go"
	const emit = "internal/worker/emit.go"
	const prefix = "package worker\nimport \"github.com/lycaon/lycaon/pkg/api\"\n"
	for _, tc := range []struct {
		rule              string
		files             map[string]string
		change, bad, good string
		file              string
		line              int
		key               string
	}{
		{
			"extension-diagnostics-are-registered-and-graded",
			map[string]string{"internal/extpacks/diag.go": `package extpacks
const DiagOne = 1
const DiagTwo = 2
var allDiagnosticCodes = []int{DiagOne, DiagTwo}
var diagnosticSeverity = map[int]int{DiagOne: 1}
`},
			"internal/extpacks/diag.go", "DiagOne: 1", "DiagOne: 1, DiagTwo: 2",
			"internal/extpacks/diag.go", 3, "DiagTwo",
		},
		{
			"worker-promote-outcomes-are-emitted",
			map[string]string{
				api:  "package api\ntype WorkerPromotePathOutcome string\nconst Posted WorkerPromotePathOutcome = \"posted\"\ntype Result struct { Status WorkerPromotePathOutcome }\n",
				emit: prefix + "func outcome() api.Result { return api.Result{Status: \"posted\"} }\nfunc posted(r api.Result) bool { return r.Status == api.Posted }\n",
			},
			emit, "\"posted\"", "api.Posted", api, 3, "Posted",
		},
		{
			"worker-promote-reasons-are-referenced",
			map[string]string{
				api:                         "package api\nconst WorkerPromoteReasonHeld = \"held\"\n",
				emit:                        "package worker\n",
				"internal/session/state.go": "package session\nconst reason = \"held\"\n",
			},
			"internal/session/state.go", "const reason = \"held\"", "import \"github.com/lycaon/lycaon/pkg/api\"\nconst reason = api.WorkerPromoteReasonHeld",
			api, 2, "WorkerPromoteReasonHeld",
		},
		{
			"provider-discovery-strategies-have-rationale",
			map[string]string{
				"internal/llm/providerprofile/profile.go":           "package providerprofile\ntype DiscoveryStrategy string\nconst Listed DiscoveryStrategy = \"listed\"\nconst Manual DiscoveryStrategy = \"manual\"\n",
				"test/contract/invariants/enumclosure/discovery.go": "package enumclosure\nvar discoveryKeepSet = map[string]string{\"listed\": \"catalog\"}\n",
			},
			"test/contract/invariants/enumclosure/discovery.go", "\"catalog\"", "\"catalog\", \"manual\": \"user selected\"",
			"internal/llm/providerprofile/profile.go", 4, "manual",
		},
		{
			"execution-capabilities-are-registered",
			map[string]string{"internal/hitl/capabilities.go": `package hitl
type ExecutionCapability string
const Shell ExecutionCapability = "shell"
const Network ExecutionCapability = "network"
type capability struct { Capability ExecutionCapability }
var executionCapabilityRegistry = []capability{{Capability: Shell}}
`},
			"internal/hitl/capabilities.go", "{Capability: Shell}", "{Capability: Shell}, {Capability: Network}",
			"internal/hitl/capabilities.go", 4, "Network",
		},
		{
			"approval-target-kinds-are-registered",
			map[string]string{
				"pkg/api/targets.go": "package api\ntype ApprovalTargetKind string\nconst TargetPath ApprovalTargetKind = \"path\"\nconst TargetHost ApprovalTargetKind = \"host\"\n",
				"internal/hitl/targets.go": `package hitl
import "github.com/lycaon/lycaon/pkg/api"
type target struct { Kind api.ApprovalTargetKind }
var approvalTargetRegistry = []target{{Kind: api.TargetPath}}
`,
			},
			"internal/hitl/targets.go", "{Kind: api.TargetPath}", "{Kind: api.TargetPath}, {Kind: api.TargetHost}",
			"pkg/api/targets.go", 4, "TargetHost",
		},
		{
			"verification-summary-handles-every-vocabulary-member",
			map[string]string{
				"pkg/api/verification.go": `package api
type VerificationDecision string
type VerificationRunDisposition string
type VerificationExecutionState string
type VerificationObservedVerdict string
type VerificationCoverage string
const Accepted VerificationDecision = "accepted"
const Kept VerificationRunDisposition = "kept"
const Finished VerificationExecutionState = "finished"
const Passed VerificationObservedVerdict = "passed"
const Full VerificationCoverage = "full"
`,
				"internal/session/verification/summary.go": `package verification
import "github.com/lycaon/lycaon/pkg/api"
var handled = []any{api.Accepted, api.Kept, api.Finished, api.Passed}
`,
			},
			"internal/session/verification/summary.go", "api.Passed}", "api.Passed, api.Full}",
			"pkg/api/verification.go", 11, "Full",
		},
		{
			"checkpoint-sentinel-errors-are-typed-and-classified",
			map[string]string{
				"internal/layeredfs/checkpoint/errors.go": "package checkpoint\ntype Error string\nconst ErrGone Error = \"gone\"\nconst ErrHeld Error = \"held\"\n",
				"internal/worker/checkpointerrors/classify.go": `package checkpointerrors
import "github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
func Classify(err checkpoint.Error) bool {
	switch err {
	case checkpoint.ErrGone:
		return true
	default:
		return false
	}
}
`,
			},
			"internal/worker/checkpointerrors/classify.go", "checkpoint.ErrGone:", "checkpoint.ErrGone, checkpoint.ErrHeld:",
			"internal/layeredfs/checkpoint/errors.go", 4, "checkpoint-error-unclassified:ErrHeld",
		},
		{
			"command-effect-classes-are-in-the-full-set",
			map[string]string{
				"internal/toolcontract/effects.go": "package toolcontract\ntype CommandEffectClass string\nconst Read CommandEffectClass = \"read_only\"\nconst Other CommandEffectClass = \"undeclared\"\nfunc AllCommandEffects() {}\n",
			},
			"internal/toolcontract/effects.go", "undeclared", "mutation",
			"internal/toolcontract/effects.go", 4, "Other",
		},
		{
			"command-effect-sets-come-from-the-class-table",
			map[string]string{
				"internal/toolcontract/effects.go": "package toolcontract\ntype CommandEffects uint16\nfunc NewCommandEffects() CommandEffects { return *new(CommandEffects) }\n",
				"internal/worker/effects.go": `package worker
import "github.com/lycaon/lycaon/internal/toolcontract"
func allowed() (es toolcontract.CommandEffects) {
	es = toolcontract.CommandEffects(15)
	return es
}
`,
			},
			"internal/worker/effects.go", "CommandEffects(15)", "NewCommandEffects()",
			"internal/worker/effects.go", 4, "internal/worker/effects.go:allowed",
		},
	} {
		t.Run(tc.rule, func(t *testing.T) {
			rule := invariantstest.Rule(t, enumclosure.Family, tc.rule)
			files := map[string]string{}
			for name, text := range tc.files {
				files["lycaon/"+name] = text
			}
			result := invariants.Evaluate(invariantstest.Fixture(t, files), rule)
			invariantstest.Expect(t, result, invariantstest.Violates, 1)
			id := invariants.ID{Call: "check", Finding: "violation", Key: tc.key}
			switch tc.rule {
			case "provider-discovery-strategies-have-rationale":
				id = invariants.ID{Call: "agree_1", Finding: "only_in_declared", Key: tc.key}
			case "extension-diagnostics-are-registered-and-graded":
				id = invariants.ID{Call: "diagnostics_diagnosticseverity", Finding: "only_in_declared", Key: tc.key}
			}
			invariantstest.ExpectSite(t, result.Violations, "lycaon/"+tc.file, tc.line, 7, id)
			path := "lycaon/" + tc.change
			files[path] = strings.Replace(files[path], tc.bad, tc.good, 1)
			invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, files), rule), invariantstest.Passes, 0)
		})
	}
}
