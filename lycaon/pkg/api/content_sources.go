package api

// HostContentSourceSpec declares one named host-origin MessageContentPart.Source
// and whether model projection may expose its text to the model.
type HostContentSourceSpec struct {
	Source       string
	ModelVisible bool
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

var hostContentSources = []HostContentSourceSpec{
	{Source: ContentSourceAuthorityNotice, ModelVisible: true},
	{Source: ContentSourcePolicyGuidance, ModelVisible: true},
	{Source: ContentSourcePolicyFeedback, ModelVisible: false},
	{Source: ContentSourceAttachmentSubjectBinding, ModelVisible: true},
	{Source: ContentSourceManagedSecretSelection, ModelVisible: true},
	{Source: ContentSourceExecutionState, ModelVisible: true},
	{Source: ContentSourceIncompleteModelOutput, ModelVisible: true},
	{Source: ContentSourceOutputTruncated, ModelVisible: true},
	{Source: ContentSourceCompaction, ModelVisible: true},
	{Source: ContentSourceCompactedChunk, ModelVisible: true},
	{Source: ContentSourceCompactionSummary, ModelVisible: true},
	{Source: ContentSourcePerception, ModelVisible: true},
	{Source: ContentSourceCheckpointApproval, ModelVisible: true},
	{Source: ContentSourceCheckpointDenial, ModelVisible: true},
	{Source: ContentSourceCheckpointDecision, ModelVisible: true},
	{Source: ContentSourceToolFeedback, ModelVisible: true},
	{Source: ContentSourceAgentPolicyScopeLimit, ModelVisible: true},
	{Source: ContentSourceAgentPolicyScopeLimitFacts, ModelVisible: true},
	{Source: ContentSourceAgentPolicyStatus, ModelVisible: true},
	{Source: ContentSourceAgentPolicyDiagnostic, ModelVisible: true},
}

var hostContentSourceIndex = func() map[string]HostContentSourceSpec {
	idx := make(map[string]HostContentSourceSpec, len(hostContentSources))
	for _, spec := range hostContentSources {
		idx[spec.Source] = spec
	}
	return idx
}()

// AllHostContentSources returns a copy of every declared host content source
// in declaration order.
func AllHostContentSources() []HostContentSourceSpec {
	out := make([]HostContentSourceSpec, len(hostContentSources))
	copy(out, hostContentSources)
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
	return ok && spec.ModelVisible
}
