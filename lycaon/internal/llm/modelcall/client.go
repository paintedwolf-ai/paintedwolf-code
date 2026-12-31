package modelcall

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/llm/turnclass"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

// RequestDebug carries optional request metadata.
type RequestDebug struct {
	CallID string

	SessionID string
	ProjectID string
	// ProjectDir scopes secret release leases.
	ProjectDir      string
	RootSessionID   string
	AgentType       string
	ParentSessionID string
	ProfileID       string
	HostTurn        bool
	Surface         string
	Iteration       int
	MaxIterations   int
	// WorkflowRevision identifies the coordinator workflow snapshot.
	WorkflowRevision int64
	// Purpose labels one-shot utility completions.
	Purpose string
	// ProducerKind names the typed session producer that composed this dispatch.
	ProducerKind SessionProducerKind
	// CommandGuidance records rendered command-guidance templates and facts.
	CommandGuidance *CommandGuidanceDebug
	// ReaderFingerprint identifies the prompt Reader this request projects;
	// empty when its host facts were unavailable.
	ReaderFingerprint string
	// LoadedTools lists the request-local loaded tools projected onto this
	// request after any budget bounding, sorted by name.
	LoadedTools []string
	// HistoryCut records where fitted history starts for prefix-reuse attribution.
	HistoryCut HistoryCutFacts
	// CloseoutObservations carries the host-assembled closeout observations
	// rendered into this request's synthesis-evidence inject; metadata only,
	// never serialized onto external provider wires.
	CloseoutObservations *CloseoutObservations `json:"-"`
}

// CloseoutObservations carries host-assembled closeout observations for the
// harness pending DTO, drawn from the same snapshot rendered into the
// synthesis-evidence inject.
type CloseoutObservations struct {
	ModelChecklist      string                                   `json:"model_authored_checklist,omitempty"`
	VerificationSummary *api.CompletionReportVerificationSummary `json:"verification_summary,omitempty"`
}

// HistoryCutFacts are the host's history cutoffs for one request. Change names
// why a cutoff moved since the previous request, empty when none did.
type HistoryCutFacts struct {
	Generation                                int
	CoveredThroughOrd                         int64
	CoveredThroughID                          string
	TailOrd, WorkingSetOrd, FitOrd, BodiesOrd int64
	Change                                    string
	LimitingDimension                         string
	Omissions                                 []HistoryOmissionInterval
}

// CommandGuidanceDebug records the command guidance templates/partials/units
// rendered and the structured facts branched on for one turn request.
type CommandGuidanceDebug struct {
	Templates []string       `json:"templates,omitempty"`
	Facts     map[string]any `json:"facts,omitempty"`
	// Error names templates that could not be read, so the list may be short.
	Error string `json:"error,omitempty"`
}

// DispatchPurposeRefresh labels a prompt-cache refresh in diagnostics.
const DispatchPurposeRefresh = "refresh"

// IsCacheRefresh reports whether the refresh producer composed this
// non-generating prompt-cache refresh.
func (r CompletionRequest) IsCacheRefresh() bool {
	return r.Debug.ProducerKind == ProducerRefresh
}

// RequestComposition says who composed a provider request.
type RequestComposition string

const (
	// CompositionConversation is the coordinator's turn: a detected credential
	// in it is the person's to release or hold.
	CompositionConversation RequestComposition = ""
	// CompositionHostUtility marks host requests that have no turn available for approval cards.
	CompositionHostUtility RequestComposition = "host_utility"
)

// RequestUrgency says whether someone is waiting on a request.
type RequestUrgency uint8

const (
	// UrgencyInteractive is a request a turn or a person waits on.
	UrgencyInteractive RequestUrgency = iota
	// UrgencyBackground is work off the latency path; it yields shared
	// compute to interactive requests.
	UrgencyBackground
)

// ToolCallProtocol selects the action grammar for one request. The default is
// native structured calls; a provider capability alone never selects a fallback.
type ToolCallProtocol string

const (
	ToolProtocolNative   ToolCallProtocol = ""
	ToolProtocolEnvelope ToolCallProtocol = "envelope"
	ToolProtocolHarmony  ToolCallProtocol = "harmony"
)

// CompletionRequest is a chat completion request to a provider.
type CompletionRequest struct {
	// EmptyResponseRecovery renders host policy only for an admitted terminal-empty retry.
	EmptyResponseRecovery func(context.Context) (string, error) `json:"-" yaml:"-"`
	ToolProtocol          ToolCallProtocol                      `json:"-" yaml:"-"`
	ReasoningRecovery     bool                                  `json:"-" yaml:"-"`
	AttemptBudget         *CompletionBudget                     `json:"-" yaml:"-"`
	ThinkingOverride      *ThinkingOverride                     `json:"-" yaml:"-"`
	ThinkingOverrideStyle modelinfo.ThinkStyle                  `json:"-" yaml:"-"`
	CatalogRules          *providerprofile.CatalogRules         `json:"-" yaml:"-"`
	ControlCapture        *RequestControlCapture                `json:"-" yaml:"-"`
	// Provenance carries the transient assembly-to-wire source side-table and
	// scoped change receipts; never serialized onto the provider wire.
	Provenance *PromptProvenance `json:"-" yaml:"-"`
	// Urgency orders this request against others for shared local compute.
	Urgency       RequestUrgency `json:"-" yaml:"-"`
	sourceCapture *SourceRequestCapture
	Model         string
	Messages      []api.Message
	Tools         []tools.ToolMeta
	// ToolUse says whether the model may call Tools in this request.
	ToolUse ToolUse
	Debug   RequestDebug
	// Composition says who composed this request. The zero value is the
	// coordinator conversation; utility calls stamp their own at one funnel.
	Composition RequestComposition
	// Think is the call site's reasoning directive.
	Think ThinkLevel
	// TurnClass is the declared class of a coordinator surface turn.
	TurnClass turnclass.Class `json:"-" yaml:"-"`
	// MaxTokens caps completion output when positive.
	MaxTokens int
	// ResponseFormat requests structured output.
	ResponseFormat *ResponseFormat
}

// EffectiveCatalogRules returns the pinned catalog-rules generation stamped by
// route resolution, or pins the currently active generation for unbound
// standalone provider calls.
func (r CompletionRequest) EffectiveCatalogRules() *providerprofile.CatalogRules {
	if r.CatalogRules != nil {
		return r.CatalogRules
	}
	return providerprofile.ActiveCatalogRules()
}

// ToolUse says whether the model may call a request's tools.
type ToolUse uint8

const (
	// ToolUseAllowed lets the model call any offered tool.
	ToolUseAllowed ToolUse = iota
	// ToolUseForbidden asks for a prose answer. Each adapter drops the tool
	// definitions where its API allows that, and otherwise keeps them with its
	// no-call control, because that API validates tool history against them.
	ToolUseForbidden
)

// ToolsCallable reports whether the model may call one of the request's tools.
func (r CompletionRequest) ToolsCallable() bool {
	return len(r.Tools) > 0 && r.ToolUse != ToolUseForbidden
}

// SystemPrompt joins system messages in request order.
func (r CompletionRequest) SystemPrompt() string {
	var b strings.Builder
	for _, m := range r.Messages {
		if m.Role != api.MessageRoleSystem {
			continue
		}
		if b.Len() > 0 {
			b.WriteString("\n\n")
		}
		b.WriteString(m.Content)
	}
	return b.String()
}

// StreamChunk is one streamed completion delta.
type StreamChunk struct {
	// ComposingTokens is the sampled token count while a native tool batch is unreleased.
	ComposingTokens int `json:"-" yaml:"-"`
	// Reset clears failed-attempt output before an internal retry.
	Reset bool `json:"-" yaml:"-"`
	// ResetReasoning drops failed-attempt output before an internal retry.
	ResetReasoning bool `json:"-" yaml:"-"`
	// Scripted marks a host-supplied fixture response, never a provider claim.
	Scripted      bool
	Content       string
	ProviderID    string
	Model         string
	RouteProvider string `json:"-" yaml:"-"`
	GenerationID  string `json:"-" yaml:"-"`
	Fallback      bool
	// Reasoning is a separate provider reasoning delta.
	Reasoning string
	// ReasoningPresent identifies a separate reasoning block without requiring text.
	ReasoningPresent bool `json:"-" yaml:"-"`
	// ReasoningDetails carries terminal structured reasoning blocks.
	ReasoningDetails    []json.RawMessage
	ToolCalls           []api.ToolCall
	ToolArgsDiagnostics map[string]toolcontract.ToolCallArgsDiagnostic `json:"-" yaml:"-"`
	Usage               TokenUsage
	AttemptUsage        *TokenUsage `json:"-" yaml:"-"`
	FinishReason        string      `json:"-" yaml:"-"`
	Done                bool
	// Progress marks an intermediate tool-call snapshot (args may be partial).
	Progress bool
	// Err is set on the terminal chunk when the provider stream failed.
	Err error
}

// ResetAttempt reports whether the chunk clears prior output from a failed attempt.
func (c StreamChunk) ResetAttempt() bool {
	return c.Reset || c.ResetReasoning
}

// Completion is an assembled model response.
type Completion struct {
	ComposingTokens int `json:"-" yaml:"-"`
	Scripted        bool
	// SourceContext is host metadata from the prepared request, never provider output.
	SourceContext *api.SourceContext
	Content       string
	// Reasoning stays separate from transcript prose.
	Reasoning string
	// ReasoningDetails preserves structured reasoning bytes.
	ReasoningDetails    []json.RawMessage
	ToolCalls           []api.ToolCall
	ToolArgsDiagnostics map[string]toolcontract.ToolCallArgsDiagnostic `json:"-" yaml:"-"`
	Usage               TokenUsage
	// A nil AttemptUsage uses Usage; an empty value means unreported.
	AttemptUsage  *TokenUsage `json:"-" yaml:"-"`
	ProviderID    string
	Model         string
	RouteProvider string `json:"-" yaml:"-"`
	GenerationID  string `json:"-" yaml:"-"`
	FinishReason  string `json:"-" yaml:"-"`
	Fallback      bool
}

// ModelReasoning projects replayable reasoning onto the transcript.
func (c *Completion) ModelReasoning() *api.ModelReasoning {
	if c == nil || c.Reasoning == "" && len(c.ReasoningDetails) == 0 {
		return nil
	}
	return &api.ModelReasoning{
		ProviderID: c.ProviderID,
		Model:      c.Model,
		Text:       c.Reasoning,
		Details:    c.ReasoningDetails,
	}
}

// ContextInputTokens excludes billable input from earlier attempts.
func (c *Completion) ContextInputTokens() int {
	if c == nil {
		return 0
	}
	if c.AttemptUsage != nil {
		return c.AttemptUsage.PromptTokens
	}
	return c.Usage.PromptTokens
}

// TokenUsage stores normalized inclusive input counts.
type TokenUsage struct {
	Incomplete                 bool `json:"incomplete,omitempty"`
	Present                    bool `json:"present,omitempty"`
	CacheCreation1HInputTokens int  `json:"cache_creation_1h_input_tokens,omitempty"`
	PromptTokens               int  `json:"prompt_tokens,omitempty"`
	CompletionTokens           int  `json:"completion_tokens,omitempty"`
	CacheReadInputTokens       int  `json:"cache_read_input_tokens,omitempty"`
	CacheCreationInputTokens   int  `json:"cache_creation_input_tokens,omitempty"`
}

// LLMClient completes and streams for session prompt loops.
type LLMClient interface {
	Complete(ctx context.Context, req CompletionRequest) (*Completion, error)
	Stream(ctx context.Context, req CompletionRequest) (<-chan StreamChunk, error)
}

// CompletionHasPayload reports visible prose or tool calls.
func CompletionHasPayload(completion *Completion) bool {
	if completion == nil {
		return false
	}
	return strings.TrimSpace(completion.Content) != "" || len(completion.ToolCalls) > 0
}

// Reported is whether the provider stated this call's token use.
func (u TokenUsage) Reported() bool {
	return u.Present || u.PromptTokens > 0 || u.CompletionTokens > 0 ||
		u.CacheReadInputTokens > 0 || u.CacheCreationInputTokens > 0
}
