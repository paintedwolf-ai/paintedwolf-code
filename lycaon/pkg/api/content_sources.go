package api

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
}

var hostContentSourceIndex = func() map[string]hostContentSourceSpec {
	idx := make(map[string]hostContentSourceSpec, len(hostContentSources))
	for _, spec := range hostContentSources {
		idx[spec.source] = spec
	}
	return idx
}()

// AllHostContentSources returns a copy of every declared host content source
// in declaration order.
func AllHostContentSources() []string {
	out := make([]string, len(hostContentSources))
	for i, spec := range hostContentSources {
		out[i] = spec.source
	}
	return out
}

// IsDeclaredHostContentSource reports whether source is declared in the host
// content-source registry.
func IsDeclaredHostContentSource(source string) bool {
	_, ok := hostContentSourceIndex[source]
	return ok
}

// HostContentSourceModelVisible reports whether a named host-origin content
// source is explicitly declared model-visible. Undeclared sources fail closed.
func HostContentSourceModelVisible(source string) bool {
	spec, ok := hostContentSourceIndex[source]
	return ok && spec.modelVisible
}
