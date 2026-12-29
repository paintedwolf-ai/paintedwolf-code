package modelcall

import (
	"context"
	"fmt"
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
	ProducerCommitDraft               SessionProducerKind = "commit_draft"
	ProducerVerifyDetect              SessionProducerKind = "verify_detect"
)

// ProducerBudgetInput supplies the route facts for a producer's pre-send cap.
type ProducerBudgetInput struct {
	RouteWindow   int
	OutputReserve int
	Headroom      int
}

// ResolvedProducerBudget is the effective pre-send budget for one dispatch.
type ResolvedProducerBudget struct {
	EffectiveInputCap int
	OutputReserve     int
	Headroom          int
}

// SessionProducerSpec declares the durable observability purpose and budget
// rule for one registered session producer kind.
type SessionProducerSpec struct {
	Kind    SessionProducerKind
	Purpose string
	// PackBounded producers size their input from their own pack
	// (compaction.yaml, file-briefing.yaml) before they send.
	PackBounded bool
}

// ResolveBudget bounds a producer's input by the route's residual capacity
// after the output reserve and the caller's headroom.
func (s SessionProducerSpec) ResolveBudget(in ProducerBudgetInput) ResolvedProducerBudget {
	headroom := max(0, in.Headroom)
	outputReserve := max(0, in.OutputReserve)
	residual := 0
	if in.RouteWindow > 0 {
		residual = max(0, in.RouteWindow-outputReserve-headroom)
	}
	return ResolvedProducerBudget{EffectiveInputCap: residual, OutputReserve: outputReserve, Headroom: headroom}
}

var registeredSessionProducers = []SessionProducerSpec{
	{Kind: ProducerCoordinator, Purpose: ""},
	{Kind: ProducerWorker, Purpose: ""},
	{Kind: ProducerCompactionInitial, Purpose: "compaction", PackBounded: true},
	{Kind: ProducerCompactionRetry, Purpose: "compaction", PackBounded: true},
	{Kind: ProducerCompactionChunk, Purpose: "compaction", PackBounded: true},
	{Kind: ProducerCompactionEnrichment, Purpose: "compaction", PackBounded: true},
	{Kind: ProducerFileBriefing, Purpose: "file_briefing", PackBounded: true},
	{Kind: ProducerBriefingToolActivity, Purpose: "tool_activity"},
	{Kind: ProducerBriefingWorkerResult, Purpose: "worker_result"},
	{Kind: ProducerBriefingSourceStep, Purpose: "source_step"},
	{Kind: ProducerBriefingApprovalRationale, Purpose: "approval_rationale"},
	{Kind: ProducerCurate, Purpose: "curate"},
	{Kind: ProducerSessionTitle, Purpose: "session_title"},
	{Kind: ProducerProjectName, Purpose: "project_name"},
	{Kind: ProducerWarmSeed, Purpose: "warm_seed"},
	{Kind: ProducerRefresh, Purpose: DispatchPurposeRefresh},
	{Kind: ProducerCommitDraft, Purpose: "commit_draft"},
	{Kind: ProducerVerifyDetect, Purpose: "verify_detect"},
}

var sessionProducerIndex, producerByPurpose = buildSessionProducerIndexes()

func buildSessionProducerIndexes() (map[SessionProducerKind]SessionProducerSpec, map[string]SessionProducerKind) {
	idx := make(map[SessionProducerKind]SessionProducerSpec, len(registeredSessionProducers))
	byPurpose := make(map[string]SessionProducerKind, len(registeredSessionProducers))
	shared := make(map[string]bool)
	for _, spec := range registeredSessionProducers {
		idx[spec.Kind] = spec
		if _, dup := byPurpose[spec.Purpose]; dup {
			shared[spec.Purpose] = true
		}
		byPurpose[spec.Purpose] = spec.Kind
	}
	// A purpose several producers share names no single producer.
	for purpose := range shared {
		delete(byPurpose, purpose)
	}
	return idx, byPurpose
}

// LookupSessionProducer returns the registered spec for kind.
func LookupSessionProducer(kind SessionProducerKind) (SessionProducerSpec, bool) {
	spec, ok := sessionProducerIndex[kind]
	return spec, ok
}

// RegisteredSessionProducers returns a copy of all registered session producer specs.
func RegisteredSessionProducers() []SessionProducerSpec {
	out := make([]SessionProducerSpec, len(registeredSessionProducers))
	copy(out, registeredSessionProducers)
	return out
}

// ProducerForPurpose returns the one registered producer whose durable
// purpose is purpose, for callers keyed by that purpose.
func ProducerForPurpose(purpose string) (SessionProducerKind, error) {
	if kind, ok := producerByPurpose[purpose]; ok {
		return kind, nil
	}
	return "", fmt.Errorf("no single registered session producer has purpose %q", purpose)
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
