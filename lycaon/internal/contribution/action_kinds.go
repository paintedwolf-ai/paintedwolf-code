package contribution

import "slices"

// actionKindSpec declares every per-kind property of one command action kind.
// actionKindSpecs is the one definition: a kind is valid only when it has an
// entry, and every per-kind rule reads its entry.
type actionKindSpec struct {
	Policy     ProviderPolicy
	Executor   Executor
	Invocation InvocationScope
	// DefaultResult is the sink when a command declares none; Results lists
	// the treatments a command may declare.
	DefaultResult ResultTreatment
	Results       []ResultTreatment
	Icon          string
	// ConsumesInput admits input fields and an interaction.
	ConsumesInput bool
	// ProducesOutput admits declared typed output fields.
	ProducesOutput bool
}

var actionKindSpecs = map[ActionKind]actionKindSpec{
	ActionEditorAction: {
		Policy: PolicyTrustedPack, Executor: ExecutorHost, Invocation: InvocationSession,
		DefaultResult: ResultReceipt, Results: []ResultTreatment{ResultReceipt}, Icon: "edit", ConsumesInput: true,
	},
	ActionWorkflowStart: {
		Policy: PolicyTrustedPack, Executor: ExecutorHost, Invocation: InvocationSession,
		DefaultResult: ResultReceipt, Results: []ResultTreatment{ResultReceipt}, Icon: "route",
	},
	ActionMCPTool: {
		Policy: PolicyTrustedPack, Executor: ExecutorHost, Invocation: InvocationSession,
		DefaultResult: ResultOutput, Results: []ResultTreatment{ResultOutput, ResultDiscard}, Icon: "tool",
		ConsumesInput: true, ProducesOutput: true,
	},
	ActionComposerPrefill: {
		Policy: PolicyTrustedPack, Executor: ExecutorHost, Invocation: InvocationProject,
		DefaultResult: ResultEffect, Results: []ResultTreatment{ResultEffect}, Icon: "edit",
	},
	ActionNavigate: {
		Policy: PolicyTrustedPack, Executor: ExecutorHost, Invocation: InvocationProject,
		DefaultResult: ResultEffect, Results: []ResultTreatment{ResultEffect}, Icon: "launcher",
	},
	ActionExternalLink: {
		Policy: PolicyTrustedPack, Executor: ExecutorHost, Invocation: InvocationProject,
		DefaultResult: ResultEffect, Results: []ResultTreatment{ResultEffect}, Icon: "link",
	},
	ActionNativeUI: {
		Policy: PolicyStockOnly, Executor: ExecutorDen, Invocation: InvocationDen,
		DefaultResult: ResultEffect, Results: []ResultTreatment{ResultEffect}, Icon: "play",
	},
	ActionOperation: {
		Policy: PolicyTrustedPack, Executor: ExecutorHost, Invocation: InvocationSession,
		DefaultResult: ResultEffect, Icon: "play", ConsumesInput: true, ProducesOutput: true,
	},
}

// admitsResult reports whether a command of kind may declare result.
// An undeclared result always takes the kind's default.
func (s actionKindSpec) admitsResult(result ResultTreatment) bool {
	return result == "" || slices.Contains(s.Results, result)
}
