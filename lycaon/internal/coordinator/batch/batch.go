package batch

import "strings"

// Coordinator batch lifecycle phases (scaffold vars coordinator_batch.phase).
const (
	PhasePreDispatch = "pre_dispatch"
	PhaseDispatch    = "dispatch"
	PhaseIntegrate   = "integrate"
	PhaseSynthesize  = "synthesize"
	PhaseClosed      = "closed"
)

// Event is a host-managed batch phase transition trigger.
type Event int

const (
	EventVisibleUserMessage Event = iota
	EventWriterTaskEnqueued
	EventOverlaysPendingIdle
	EventSynthesisReady
	EventGroundedSynthesisAccepted
)

// State is the live batch phase + epoch read from scaffold vars.
type State struct {
	Phase string
	Seq   int
}

// Lifecycle order sets the monotone transition rank within an epoch.
// Predispatch is host-only. Every published phase carries its host name.
var lifecycle = [...]struct {
	phase     string
	event     Event
	published bool
}{
	{PhasePreDispatch, EventVisibleUserMessage, false},
	{PhaseDispatch, EventWriterTaskEnqueued, true},
	{PhaseIntegrate, EventOverlaysPendingIdle, true},
	{PhaseSynthesize, EventSynthesisReady, true},
	{PhaseClosed, EventGroundedSynthesisAccepted, true},
}

// AllPhases returns the coordinator batch lifecycle in transition order.
func AllPhases() []string {
	out := make([]string, len(lifecycle))
	for i, step := range lifecycle {
		out[i] = step.phase
	}
	return out
}

func targetPhaseForEvent(ev Event) string {
	for _, step := range lifecycle {
		if step.event == ev {
			return step.phase
		}
	}
	return ""
}

func phaseRank(phase string) int {
	phase = strings.TrimSpace(strings.ToLower(phase))
	if phase == "" {
		phase = PhasePreDispatch
	}
	for i, step := range lifecycle {
		if step.phase == phase {
			return i + 1
		}
	}
	return 0
}

// Read returns batch phase state from scaffold vars.
func Read(vars map[string]any) State {
	cb, _ := vars["coordinator_batch"].(map[string]any)
	if cb == nil {
		return State{Phase: PhasePreDispatch, Seq: 0}
	}
	phase, _ := cb["phase"].(string)
	phase = strings.TrimSpace(phase)
	if phase == "" {
		phase = PhasePreDispatch
	}
	return State{Phase: phase, Seq: seqInt(cb["seq"])}
}

func seqInt(raw any) int {
	switch v := raw.(type) {
	case int:
		return v
	case int32:
		return int(v)
	case int64:
		return int(v)
	case float64:
		return int(v)
	default:
		return 0
	}
}

func cloneVars(vars map[string]any) map[string]any {
	if vars == nil {
		return map[string]any{}
	}
	out := make(map[string]any, len(vars))
	for k, v := range vars {
		out[k] = v
	}
	return out
}

func write(vars map[string]any, state State) map[string]any {
	vars = cloneVars(vars)
	vars["coordinator_batch"] = map[string]any{
		"phase": strings.TrimSpace(state.Phase),
		"seq":   state.Seq,
	}
	return vars
}

// ApplyTransition mutates vars for one batch event. eventSeq fences stale events.
func ApplyTransition(vars map[string]any, ev Event, eventSeq int) (map[string]any, State, bool) {
	cur := Read(vars)
	target := targetPhaseForEvent(ev)
	if target == "" {
		return vars, cur, false
	}

	if ev == EventVisibleUserMessage {
		next := State{Phase: PhasePreDispatch, Seq: cur.Seq + 1}
		return write(vars, next), next, true
	}

	if eventSeq > 0 && eventSeq < cur.Seq {
		return vars, cur, false
	}

	targetRank := phaseRank(target)
	curRank := phaseRank(cur.Phase)
	if targetRank <= curRank {
		return vars, cur, false
	}

	next := State{Phase: target, Seq: cur.Seq}
	return write(vars, next), next, true
}
