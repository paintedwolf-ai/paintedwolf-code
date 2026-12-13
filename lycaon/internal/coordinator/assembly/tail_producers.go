package assembly

// TailProducerID identifies one dynamic prompt block emitted after stable
// history in coordinator or worker completion assembly.
type TailProducerID string

const (
	TailProducerNestedAgentsMD      TailProducerID = "nested_agents_md_policies"
	TailProducerModeTransition      TailProducerID = "mode_transition_inject"
	TailProducerCommandJobs         TailProducerID = "command_jobs_inject"
	TailProducerWorkerRound         TailProducerID = "worker_round_inject"
	TailProducerWorkerMessages      TailProducerID = "worker_messages_inject"
	TailProducerWatchDelivery       TailProducerID = "watch_delivery_inject"
	TailProducerSynthesisEvidence   TailProducerID = "synthesis_evidence_inject"
	TailProducerTurnState           TailProducerID = "turn_state_inject"
	TailProducerCoordinatorRun      TailProducerID = "coordinator_run_inject"
	TailProducerWorkerBoard         TailProducerID = "worker_board_inject"
	TailProducerWorkerLeg           TailProducerID = "worker_leg_inject"
	TailProducerCoordinatorBoard    TailProducerID = "coordinator_board_inject"
	TailProducerExecutionState      TailProducerID = "execution_state_inject"
	TailProducerToolProcedures      TailProducerID = "tool_procedures_inject"
	TailProducerCompletionCue       TailProducerID = "completion_cue_inject"
	TailProducerPolicyFeedback      TailProducerID = "policy_feedback_inject"
)

// TailProducerIDs returns every registered dynamic tail producer in assembly order.
func TailProducerIDs() []TailProducerID {
	return []TailProducerID{
		TailProducerNestedAgentsMD,
		TailProducerModeTransition,
		TailProducerCommandJobs,
		TailProducerWorkerRound,
		TailProducerWorkerMessages,
		TailProducerWatchDelivery,
		TailProducerSynthesisEvidence,
		TailProducerTurnState,
		TailProducerCoordinatorRun,
		TailProducerWorkerBoard,
		TailProducerWorkerLeg,
		TailProducerCoordinatorBoard,
		TailProducerExecutionState,
		TailProducerToolProcedures,
		TailProducerCompletionCue,
		TailProducerPolicyFeedback,
	}
}
