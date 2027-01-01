package api

import "iter"

// hostContentSourceSpec declares one named host-origin MessageContentPart.Source
// and whether model projection may expose its text to the model.
type hostContentSourceSpec struct {
	source       string
	modelVisible bool
}

// Named MessageContentPart.Source values emitted for host-origin parts.
// Model projection fails closed for any non-empty host source not declared
// visible here.
const (
	ContentSourceAuthorityNotice            = "content_authority_notice"
	ContentSourcePolicyGuidance             = "policy_guidance"
	ContentSourcePolicyFeedback             = "policy_feedback"
	ContentSourceAttachmentSubjectBinding   = "attachment_subject_binding"
	ContentSourceManagedSecretSelection     = "managed-secret-selection"
	ContentSourceExecutionState             = "execution_state"
	ContentSourceIncompleteModelOutput      = "incomplete_model_output"
	ContentSourceOutputTruncated            = "output_truncated"
	ContentSourceCompaction                 = "compaction"
	ContentSourceCompactedChunk             = "compacted_chunk"
	ContentSourceCompactionSummary          = "compaction_summary"
	ContentSourcePerception                 = "perception"
	ContentSourceCheckpointApproval         = "checkpoint_approval"
	ContentSourceCheckpointDenial           = "checkpoint_denial"
	ContentSourceCheckpointDecision         = "checkpoint_decision"
	ContentSourceToolFeedback               = "tool_feedback"
	ContentSourceAgentPolicyScopeLimit      = "agent_policy_scope_limit"
	ContentSourceAgentPolicyScopeLimitFacts = "agent_policy_scope_limit_facts"
	ContentSourceAgentPolicyStatus          = "agent_policy_status"
	ContentSourceAgentPolicyDiagnostic      = "agent_policy_diagnostic"
	// ContentSourceKickInstruction marks the one-decision instruction part of a host kick.
	ContentSourceKickInstruction = "kick_instruction"
	// ContentSourceWorkerResultData marks attributed result data of finished work retained across turns.
	ContentSourceWorkerResultData = "worker_result_data"
	// ContentSourceWorkerReportNote marks the host's note on a worker report that
	// is over its limit and that no file holds.
	ContentSourceWorkerReportNote = "worker_report_note"
	// ContentSourceWorkerReportShortened marks the host's note on a worker report
	// of which the model is shown only the start.
	ContentSourceWorkerReportShortened = "worker_report_shortened"
	// ContentSourceHistoricalWaitEvent marks a resolved wait replayed as historical data.
	ContentSourceHistoricalWaitEvent = "historical_wait_event"
)

var hostContentSources = []hostContentSourceSpec{
	{source: ContentSourceAuthorityNotice, modelVisible: true},
	{source: ContentSourcePolicyGuidance, modelVisible: true},
	{source: ContentSourcePolicyFeedback, modelVisible: false},
	{source: ContentSourceAttachmentSubjectBinding, modelVisible: true},
	{source: ContentSourceManagedSecretSelection, modelVisible: true},
	{source: ContentSourceExecutionState, modelVisible: true},
	{source: ContentSourceIncompleteModelOutput, modelVisible: true},
	{source: ContentSourceOutputTruncated, modelVisible: true},
	{source: ContentSourceCompaction, modelVisible: true},
	{source: ContentSourceCompactedChunk, modelVisible: true},
	{source: ContentSourceCompactionSummary, modelVisible: true},
	{source: ContentSourcePerception, modelVisible: true},
	{source: ContentSourceCheckpointApproval, modelVisible: true},
	{source: ContentSourceCheckpointDenial, modelVisible: true},
	{source: ContentSourceCheckpointDecision, modelVisible: true},
	{source: ContentSourceToolFeedback, modelVisible: true},
	{source: ContentSourceAgentPolicyScopeLimit, modelVisible: true},
	{source: ContentSourceAgentPolicyScopeLimitFacts, modelVisible: true},
	{source: ContentSourceAgentPolicyStatus, modelVisible: true},
	{source: ContentSourceAgentPolicyDiagnostic, modelVisible: true},
	{source: ContentSourceKickInstruction, modelVisible: true},
	{source: ContentSourceWorkerResultData, modelVisible: true},
	{source: ContentSourceWorkerReportNote, modelVisible: true},
	{source: ContentSourceWorkerReportShortened, modelVisible: true},
	{source: ContentSourceHistoricalWaitEvent, modelVisible: true},
}

var hostContentSourceIndex = func() map[string]bool {
	idx := make(map[string]bool, len(hostContentSources))
	for source, visible := range HostContentSources() {
		idx[source] = visible
	}
	return idx
}()

// HostContentSources yields each declared host content source and its
// model-visibility policy in declaration order.
func HostContentSources() iter.Seq2[string, bool] {
	return func(yield func(string, bool) bool) {
		for _, spec := range hostContentSources {
			if !yield(spec.source, spec.modelVisible) {
				return
			}
		}
	}
}

// HostContentSourceModelVisible reports whether a named host-origin content
// source is explicitly declared model-visible. Undeclared sources fail closed.
func HostContentSourceModelVisible(source string) bool {
	return hostContentSourceIndex[source]
}
