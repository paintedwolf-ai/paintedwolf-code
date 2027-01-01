// Package promptresult names the outcome of running one prompt turn.
package promptresult

import "github.com/lycaon/lycaon/internal/toolreach"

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

// OutputTruncatedOutcome describes a turn that settled at the output ceiling.
type OutputTruncatedOutcome struct {
	NoticeMessageID  string `json:"notice_message_id,omitempty"`
	CompletionTokens int    `json:"completion_tokens,omitempty"`
	NoCallsReleased  bool   `json:"no_calls_released,omitempty"`

	ProviderID          string `json:"provider_id,omitempty"`
	Model               string `json:"model,omitempty"`
	FinishReason        string `json:"finish_reason,omitempty"`
	MaxTokens           int    `json:"max_tokens,omitempty"`
	ConfiguredMaxTokens int    `json:"configured_max_tokens,omitempty"`
	ProviderMaxTokens   int    `json:"provider_max_tokens,omitempty"`
	LowOutputCeiling    bool   `json:"low_output_ceiling,omitempty"`
	NoAutomaticRetry    bool   `json:"no_automatic_retry,omitempty"`
	ToolCallTruncated   bool   `json:"tool_call_truncated,omitempty"`
	ToolName            string `json:"tool_name,omitempty"`
	ToolArgsBytes       int    `json:"tool_args_bytes,omitempty"`
	Notice              string `json:"notice,omitempty"`
}

// EligibilityStatus classifies whether a turn's proposed final report may
// establish ordinary assignment completion.
type EligibilityStatus string

const (
	EligibilityStatusUnspecified   EligibilityStatus = ""
	EligibilityStatusEligible      EligibilityStatus = "eligible"
	EligibilityStatusBlockedReport EligibilityStatus = "blocked_report"
	EligibilityStatusBlocked       EligibilityStatus = "blocked"
	EligibilityStatusSideReply     EligibilityStatus = "side_reply"
	EligibilityStatusExempt        EligibilityStatus = "exempt"
	EligibilityStatusUnknown       EligibilityStatus = "unknown"
)

// EligibilityDisposition is the versioned shared disposition carried from
// report admission through promptloop to turn settlement so settlement receives
// the exact same decision without reconstructing booleans.
type EligibilityDisposition struct {
	TurnTools              []string          `json:"-"`
	Reach                  toolreach.Request `json:"-"`
	SourceVerifyBlocked    bool              `json:"-"`
	SourceVerifyBlockerKey string            `json:"-"`
	Status                 EligibilityStatus `json:"status,omitempty"`
	BlockReason            string            `json:"block_reason,omitempty"`
	// Unread is what kept an unknown status from being decided.
	Unread     error  `json:"-"`
	RemedyCode string `json:"remedy_code,omitempty"`
	// RefusalFacts fills the text of RemedyCode.
	RefusalFacts          map[string]any `json:"-"`
	WorkerGeneration      int64          `json:"worker_generation,omitempty"`
	ProgressVersion       int64          `json:"progress_version,omitempty"`
	RunID                 string         `json:"run_id,omitempty"`
	IntentID              string         `json:"intent_id,omitempty"`
	PendingProgressCount  int            `json:"pending_progress_count,omitempty"`
	PendingRows           []string       `json:"pending_rows,omitempty"`
	HasActiveWorkers      bool           `json:"has_active_workers,omitempty"`
	HasPendingDeliveries  bool           `json:"has_pending_deliveries,omitempty"`
	HasUnaccountedResults bool           `json:"has_unaccounted_results,omitempty"`
	HasUnresolvedOverlays bool           `json:"has_unresolved_overlays,omitempty"`
	HasAskingDecisions    bool           `json:"has_asking_decisions,omitempty"`
	HasActionablePrereqs  bool           `json:"has_actionable_prereqs,omitempty"`
	HasOpenPartialOutcome bool           `json:"has_open_partial_outcome,omitempty"`
	PlanTerminalWithNA    bool           `json:"plan_terminal_with_na,omitempty"`
	SubstantiveKey        string         `json:"substantive_key,omitempty"`
}

// AllowsOrdinaryCompletion reports whether this disposition permits establishing
// ordinary assignment completion.
func (d *EligibilityDisposition) AllowsOrdinaryCompletion() bool {
	if d == nil {
		return true
	}
	return d.Status == EligibilityStatusEligible || d.Status == EligibilityStatusExempt || d.Status == EligibilityStatusUnspecified
}

// AllowsBlockedReport permits reporting a failure without closing the assignment.
func (d *EligibilityDisposition) AllowsBlockedReport() bool {
	return d != nil && d.Status == EligibilityStatusBlockedReport
}

// The zero value enforces ordinary completion.
type CompletionBarrierMode int

const (
	CompletionBarrierOrdinary CompletionBarrierMode = iota
	CompletionBarrierBlockedReport
	CompletionBarrierSideReply
)

// IsSideReply reports whether the reply is a separate informational answer to a
// direct user turn while a prior assignment continues independently.
func (d *EligibilityDisposition) IsSideReply() bool {
	return d != nil && d.Status == EligibilityStatusSideReply
}

// HasLiveDependency reports whether a live worker round or pending delivery
// owns continuation of the assignment.
func (d *EligibilityDisposition) HasLiveDependency() bool {
	return d != nil && (d.HasActiveWorkers || d.HasPendingDeliveries)
}

// StaleAgainst reports whether the observed version or substantive facts
// changed between d and current.
func (d *EligibilityDisposition) StaleAgainst(current *EligibilityDisposition) bool {
	if d == nil || current == nil {
		return false
	}
	return d.WorkerGeneration != current.WorkerGeneration ||
		d.ProgressVersion != current.ProgressVersion ||
		d.RunID != current.RunID ||
		d.IntentID != current.IntentID ||
		d.Status != current.Status ||
		d.SubstantiveKey != current.SubstantiveKey ||
		d.SourceVerifyBlocked != current.SourceVerifyBlocked ||
		d.SourceVerifyBlockerKey != current.SourceVerifyBlockerKey
}

// CloseoutBlocked records why a turn stopped at a gated closeout while the
// workflow remains resumable at the named phase.
type CloseoutBlocked struct {
	Code           string   `json:"code"`
	Phase          string   `json:"phase,omitempty"`
	OpenGateLeaves []string `json:"open_gate_leaves,omitempty"`
	PendingRows    []string `json:"pending_rows,omitempty"`
	// Notice is the person-facing message the code's catalog entry rendered.
	Notice string `json:"notice,omitempty"`
}

// Result identifies the assistant message a prompt turn produced.
type Result struct {
	MessageID string
	Outcome   Outcome `json:"outcome,omitempty"`
	// OutputTruncated describes the output-limit termination when Outcome is
	// OutcomeOutputTruncated.
	OutputTruncated *OutputTruncatedOutcome `json:"output_truncated,omitempty"`
	CloseoutBlocked *CloseoutBlocked        `json:"closeout_blocked,omitempty"`
	Eligibility     *EligibilityDisposition `json:"eligibility,omitempty"`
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
