// Package promptresult names the outcome of running one prompt turn.
package promptresult

import (
	"slices"

	"github.com/lycaon/lycaon/internal/toolreach"
)

// Outcome classifies how a prompt turn finished.
type Outcome string

const (
	// OutcomeCompleted is the default normal turn outcome.
	OutcomeCompleted       Outcome = ""
	OutcomeCloseoutBlocked Outcome = "closeout_blocked"
	// OutcomeOutputTruncated marks a turn that ended cleanly after a recovery
	// attempt also stopped on an output token limit with no usable content.
	OutcomeOutputTruncated Outcome = "output_truncated"
	// OutcomeSpendLimit marks a worker round fenced at the armed spend limit
	// before another model call.
	OutcomeSpendLimit Outcome = "spend_limit"
)

// RecoveryStageOutcome records the actual terminal observation for one bounded call.
type RecoveryStageOutcome struct {
	CallID           string `json:"call_id,omitempty"`
	FinishReason     string `json:"finish_reason,omitempty"`
	CompletionTokens int    `json:"completion_tokens,omitempty"`
}

// portableTools are the tools a portable replacement may call.
var portableTools = []string{"command", "python"}

// PortableTools returns the tools a portable replacement may call.
func PortableTools() []string { return slices.Clone(portableTools) }

// IsPortableTool reports whether a portable replacement may call the tool.
func IsPortableTool(name string) bool { return slices.Contains(portableTools, name) }

// PortableReplacement links a completed model call with its original failed
// attempt. The ordinary invocation receipt records whether the tool ran.
type PortableReplacement struct {
	InvocationReceiptID string                `json:"invocation_receipt_id,omitempty"`
	ProgressStamp       string                `json:"progress_stamp,omitempty"`
	ProgressReceiptID   string                `json:"progress_receipt_id,omitempty"`
	OriginalCallID      string                `json:"original_call_id"`
	Plan                *RecoveryStageOutcome `json:"plan,omitempty"`
	Action              *RecoveryStageOutcome `json:"action"`
	ToolCallID          string                `json:"tool_call_id"`
}

// OutputTruncatedOutcome describes a turn that settled at the output ceiling.
type OutputTruncatedOutcome struct {
	NoticeMessageID  string `json:"notice_message_id,omitempty"`
	CompletionTokens int    `json:"completion_tokens,omitempty"`
	NoCallsReleased  bool   `json:"no_calls_released,omitempty"`

	ProgressReceiptID   string                `json:"progress_receipt_id,omitempty"`
	CallID              string                `json:"call_id,omitempty"`
	RecoveryPlan        *RecoveryStageOutcome `json:"recovery_plan,omitempty"`
	RecoveryAction      *RecoveryStageOutcome `json:"recovery_action,omitempty"`
	ProviderID          string                `json:"provider_id,omitempty"`
	Model               string                `json:"model,omitempty"`
	FinishReason        string                `json:"finish_reason,omitempty"`
	MaxTokens           int                   `json:"max_tokens,omitempty"`
	ConfiguredMaxTokens int                   `json:"configured_max_tokens,omitempty"`
	ProviderMaxTokens   int                   `json:"provider_max_tokens,omitempty"`
	LowOutputCeiling    bool                  `json:"low_output_ceiling,omitempty"`
	NoAutomaticRetry    bool                  `json:"no_automatic_retry,omitempty"`
	ToolCallTruncated   bool                  `json:"tool_call_truncated,omitempty"`
	ToolName            string                `json:"tool_name,omitempty"`
	ToolArgsBytes       int                   `json:"tool_args_bytes,omitempty"`
	Notice              string                `json:"notice,omitempty"`
}

// CloseoutBlocked records why a turn stopped at a gated closeout while the
// workflow remains resumable at the named phase.
type CloseoutBlocked struct {
	Code           string   `json:"code"`
	Phase          string   `json:"phase,omitempty"`
	OpenGateLeaves []string `json:"open_gate_leaves,omitempty"`
	// Notice is the person-facing message the code's catalog entry rendered.
	Notice string `json:"notice,omitempty"`
}

// Result identifies the assistant message a prompt turn produced.
type Result struct {
	MessageID string
	Outcome   Outcome `json:"outcome,omitempty"`
	// OutputTruncated describes the output-limit termination when Outcome is
	// OutcomeOutputTruncated.
	OutputTruncated     *OutputTruncatedOutcome `json:"output_truncated,omitempty"`
	PortableReplacement *PortableReplacement    `json:"portable_replacement,omitempty"`
	CloseoutBlocked     *CloseoutBlocked        `json:"closeout_blocked,omitempty"`
	// Reach is what the final model request could call. It is
	// not persisted: a replayed or recovered result carries none.
	Reach toolreach.Request `json:"-"`
}

// RequestReach is nil-safe: a missing result reaches nothing.
func (r *Result) RequestReach() toolreach.Request {
	if r == nil {
		return toolreach.Request{}
	}
	return r.Reach
}

// IsCloseoutBlocked reports whether the turn settled as closeout_blocked.
func (r *Result) IsCloseoutBlocked() bool {
	return r != nil && r.Outcome == OutcomeCloseoutBlocked
}
