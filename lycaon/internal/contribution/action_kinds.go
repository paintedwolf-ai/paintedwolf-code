package contribution

import "slices"

// actionKindSpec declares every per-kind property of one command action kind.
// actionKindSpecs is the one definition: a kind is valid only when it has an
// entry, and every per-kind rule reads its entry.
type actionKindSpec struct {
	Policy     ProviderPolicy
	Executor   api.ContributionExecutor
	Invocation api.ContributionInvocationScope
	// DefaultResult is the sink when a command declares none; Results lists
	// the treatments a command may declare.
	DefaultResult api.ContributionResultTreatment
	Results       []api.ContributionResultTreatment
	Icon          string
	// ConsumesInput admits input fields and an interaction.
	ConsumesInput bool
	// ProducesOutput admits declared typed output fields.
	ProducesOutput bool
}

var actionKindSpecs = map[api.ContributionActionKind]actionKindSpec{
	ActionEditorAction: {
		Policy: PolicyTrustedPack, Executor: api.ContributionExecutorHost, Invocation: api.ContributionInvocationSession,
		DefaultResult: api.ContributionResultReceipt, Results: []api.ContributionResultTreatment{api.ContributionResultReceipt}, Icon: "edit", ConsumesInput: true,
	},
	ActionWorkflowStart: {
		Policy: PolicyTrustedPack, Executor: api.ContributionExecutorHost, Invocation: api.ContributionInvocationSession,
		DefaultResult: api.ContributionResultReceipt, Results: []api.ContributionResultTreatment{api.ContributionResultReceipt}, Icon: "route",
	},
	ActionMCPTool: {
		Policy: PolicyTrustedPack, Executor: api.ContributionExecutorHost, Invocation: api.ContributionInvocationSession,
		DefaultResult: api.ContributionResultOutput, Results: []api.ContributionResultTreatment{api.ContributionResultOutput, api.ContributionResultDiscard}, Icon: "tool",
		ConsumesInput: true, ProducesOutput: true,
	},
	ActionComposerPrefill: {
		Policy: PolicyTrustedPack, Executor: api.ContributionExecutorHost, Invocation: api.ContributionInvocationProject,
		DefaultResult: api.ContributionResultEffect, Results: []api.ContributionResultTreatment{api.ContributionResultEffect}, Icon: "edit",
	},
	ActionNavigate: {
		Policy: PolicyTrustedPack, Executor: api.ContributionExecutorHost, Invocation: api.ContributionInvocationProject,
		DefaultResult: api.ContributionResultEffect, Results: []api.ContributionResultTreatment{api.ContributionResultEffect}, Icon: "launcher",
	},
	ActionExternalLink: {
		Policy: PolicyTrustedPack, Executor: api.ContributionExecutorHost, Invocation: api.ContributionInvocationProject,
		DefaultResult: api.ContributionResultEffect, Results: []api.ContributionResultTreatment{api.ContributionResultEffect}, Icon: "link",
	},
	ActionNativeUI: {
		Policy: PolicyStockOnly, Executor: api.ContributionExecutorDen, Invocation: api.ContributionInvocationDen,
		DefaultResult: api.ContributionResultEffect, Results: []api.ContributionResultTreatment{api.ContributionResultEffect}, Icon: "play",
	},
	ActionOperation: {
		Policy: PolicyTrustedPack, Executor: api.ContributionExecutorHost, Invocation: api.ContributionInvocationSession,
		DefaultResult: api.ContributionResultEffect, Icon: "play", ConsumesInput: true, ProducesOutput: true,
	},
}

// admitsResult reports whether a command of kind may declare result.
// An undeclared result always takes the kind's default.
func (s actionKindSpec) admitsResult(result api.ContributionResultTreatment) bool {
	return result == "" || slices.Contains(s.Results, result)
}
