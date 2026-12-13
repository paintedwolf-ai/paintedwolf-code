package modelcall

import (
	"context"
	"slices"
	"strings"
)

// SessionProducerKind identifies the typed host producer that composed a
// session-scoped model dispatch. Durable observability Purpose strings remain
// separate so existing telemetry and cost queries keep their vocabulary.
type SessionProducerKind string

const (
	ProducerCoordinator               SessionProducerKind = "coordinator"
	ProducerWorker                    SessionProducerKind = "worker"
	ProducerCompactionInitial         SessionProducerKind = "compaction_initial"
	ProducerCompactionRetry           SessionProducerKind = "compaction_retry"
	ProducerCompactionChunk           SessionProducerKind = "compaction_chunk"
	ProducerCompactionEnrichment      SessionProducerKind = "compaction_enrichment"
	ProducerFileBriefing              SessionProducerKind = "file_briefing"
	ProducerBriefingToolActivity      SessionProducerKind = "briefing_tool_activity"
	ProducerBriefingWorkerResult      SessionProducerKind = "briefing_worker_result"
	ProducerBriefingSourceStep        SessionProducerKind = "briefing_source_step"
	ProducerBriefingApprovalRationale SessionProducerKind = "briefing_approval_rationale"
	ProducerCurate                    SessionProducerKind = "curate"
	ProducerSessionTitle              SessionProducerKind = "session_title"
	ProducerProjectName               SessionProducerKind = "project_name"
	ProducerWarmSeed                  SessionProducerKind = "warm_seed"
	ProducerRefresh                   SessionProducerKind = "refresh"
)

const defaultProducerHeadroomTokens = 1024

// ProducerBudgetInput supplies route and configuration facts for resolving a
// producer's effective pre-send input cap.
type ProducerBudgetInput struct {
	RouteWindow           int
	OutputReserve         int
	Headroom              int
	InstructionTokens     int
	ConfigInputCapTokens  int
	ConfigOutputCapTokens int
}

// ResolvedProducerBudget is the effective pre-send budget for one dispatch.
type ResolvedProducerBudget struct {
	Kind              SessionProducerKind
	Source            string
	EffectiveInputCap int
	ResidualCapacity  int
	OutputReserve     int
	Headroom          int
	UsesResidualCap   bool
}

// SessionProducerSpec declares the durable observability purpose and budget
// resolution rule for one registered session producer kind.
type SessionProducerSpec struct {
	Kind               SessionProducerKind
	Purpose            string
	BudgetSource       string
	DefaultInputCap    int
	DefaultOutputCap   int
	HasConfigInputCap  bool
	IsForeground       bool
}

// ResolveBudget computes the effective pre-send input budget for this producer.
// Producers without a declared config cap are bounded by the selected route's
// residual usable capacity after output, headroom, and instruction reserves.
func (s SessionProducerSpec) ResolveBudget(in ProducerBudgetInput) ResolvedProducerBudget {
	headroom := in.Headroom
	if headroom <= 0 {
		headroom = defaultProducerHeadroomTokens
	}
	outputReserve := in.OutputReserve
	if outputReserve <= 0 {
		outputReserve = in.ConfigOutputCapTokens
	}
	if outputReserve <= 0 {
		outputReserve = s.DefaultOutputCap
	}
	instruction := max(0, in.InstructionTokens)
	residual := 0
	if in.RouteWindow > 0 {
		residual = max(0, in.RouteWindow-outputReserve-headroom-instruction)
	}
	out := ResolvedProducerBudget{
		Kind:             s.Kind,
		Source:           s.BudgetSource,
		ResidualCapacity: residual,
		OutputReserve:    outputReserve,
		Headroom:         headroom,
		UsesResidualCap:  !s.HasConfigInputCap,
	}
	if s.HasConfigInputCap {
		cfgCap := in.ConfigInputCapTokens
		if cfgCap <= 0 {
			cfgCap = s.DefaultInputCap
		}
		if in.RouteWindow > 0 && residual < cfgCap {
			out.EffectiveInputCap = residual
		} else {
			out.EffectiveInputCap = cfgCap
		}
		return out
	}
	out.EffectiveInputCap = residual
	return out
}

var registeredSessionProducers = []SessionProducerSpec{
	{Kind: ProducerCoordinator, Purpose: "", BudgetSource: "route_request_budget", IsForeground: true},
	{Kind: ProducerWorker, Purpose: "", BudgetSource: "route_request_budget", IsForeground: true},
	{Kind: ProducerCompactionInitial, Purpose: "compaction", BudgetSource: "compaction.yaml:summary_input_tokens", DefaultInputCap: 8192, DefaultOutputCap: 1536, HasConfigInputCap: true},
	{Kind: ProducerCompactionRetry, Purpose: "compaction", BudgetSource: "compaction.yaml:summary_retry_input_tokens", DefaultInputCap: 3072, DefaultOutputCap: 1536, HasConfigInputCap: true},
	{Kind: ProducerCompactionChunk, Purpose: "compaction", BudgetSource: "compaction.yaml:chunk_token_threshold", DefaultInputCap: 1800, DefaultOutputCap: 1000, HasConfigInputCap: true},
	{Kind: ProducerCompactionEnrichment, Purpose: "compaction", BudgetSource: "compaction.yaml:summary_input_tokens", DefaultInputCap: 8192, DefaultOutputCap: 1536, HasConfigInputCap: true},
	{Kind: ProducerFileBriefing, Purpose: "file_briefing", BudgetSource: "file-briefing.yaml:material.prompt_budget_tokens", DefaultInputCap: 1800, DefaultOutputCap: 256, HasConfigInputCap: true},
	{Kind: ProducerBriefingToolActivity, Purpose: "tool_activity", BudgetSource: "residual_route_window"},
	{Kind: ProducerBriefingWorkerResult, Purpose: "worker_result", BudgetSource: "residual_route_window"},
	{Kind: ProducerBriefingSourceStep, Purpose: "source_step", BudgetSource: "residual_route_window"},
	{Kind: ProducerBriefingApprovalRationale, Purpose: "approval_rationale", BudgetSource: "residual_route_window"},
	{Kind: ProducerCurate, Purpose: "curate", BudgetSource: "residual_route_window"},
	{Kind: ProducerSessionTitle, Purpose: "session_title", BudgetSource: "residual_route_window", DefaultOutputCap: 1024},
	{Kind: ProducerProjectName, Purpose: "project_name", BudgetSource: "residual_route_window", DefaultOutputCap: 1024},
	{Kind: ProducerWarmSeed, Purpose: "warm_seed", BudgetSource: "residual_route_window"},
	{Kind: ProducerRefresh, Purpose: "refresh", BudgetSource: "residual_route_window"},
}

var sessionProducerIndex = buildSessionProducerIndex()

func buildSessionProducerIndex() map[SessionProducerKind]SessionProducerSpec {
	idx := make(map[SessionProducerKind]SessionProducerSpec, len(registeredSessionProducers))
	for _, spec := range registeredSessionProducers {
		idx[spec.Kind] = spec
	}
	return idx
}

// RegisteredSessionProducers returns all registered session producer specs in
// canonical declaration order.
func RegisteredSessionProducers() []SessionProducerSpec {
	return slices.Clone(registeredSessionProducers)
}

// RegisteredSessionProducerKinds returns all registered session producer kinds
// in canonical declaration order.
func RegisteredSessionProducerKinds() []SessionProducerKind {
	out := make([]SessionProducerKind, len(registeredSessionProducers))
	for i, spec := range registeredSessionProducers {
		out[i] = spec.Kind
	}
	return out
}

// LookupSessionProducer returns the registered spec for kind.
func LookupSessionProducer(kind SessionProducerKind) (SessionProducerSpec, bool) {
	spec, ok := sessionProducerIndex[kind]
	return spec, ok
}

// ResolveSessionProducerBudget resolves the effective pre-send budget for kind.
func ResolveSessionProducerBudget(kind SessionProducerKind, in ProducerBudgetInput) (ResolvedProducerBudget, bool) {
	spec, ok := sessionProducerIndex[kind]
	if !ok {
		return ResolvedProducerBudget{}, false
	}
	return spec.ResolveBudget(in), true
}

// SessionProducerKindForPurpose maps a durable observability Purpose string to
// its default SessionProducerKind when the caller did not stamp a finer kind.
func SessionProducerKindForPurpose(purpose string) SessionProducerKind {
	switch strings.TrimSpace(purpose) {
	case "compaction", "compaction_turn":
		return ProducerCompactionInitial
	case "file_briefing":
		return ProducerFileBriefing
	case "tool_activity":
		return ProducerBriefingToolActivity
	case "worker_result":
		return ProducerBriefingWorkerResult
	case "source_step":
		return ProducerBriefingSourceStep
	case "approval_rationale":
		return ProducerBriefingApprovalRationale
	case "curate":
		return ProducerCurate
	case "session_title":
		return ProducerSessionTitle
	case "project_name":
		return ProducerProjectName
	case "warm_seed":
		return ProducerWarmSeed
	case "refresh":
		return ProducerRefresh
	default:
		return ""
	}
}

type sessionProducerKindCtxKey struct{}

// WithSessionProducerKind annotates ctx with the active session producer kind.
func WithSessionProducerKind(ctx context.Context, kind SessionProducerKind) context.Context {
	if ctx == nil || kind == "" {
		return ctx
	}
	return context.WithValue(ctx, sessionProducerKindCtxKey{}, kind)
}

// SessionProducerKindFromContext returns the producer kind stamped on ctx.
func SessionProducerKindFromContext(ctx context.Context) SessionProducerKind {
	if ctx == nil {
		return ""
	}
	kind, _ := ctx.Value(sessionProducerKindCtxKey{}).(SessionProducerKind)
	return kind
}
