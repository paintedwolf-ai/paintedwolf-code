package presentation

import (
	"github.com/lycaon/lycaon/pkg/api"
	"net/url"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/vocabulary"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	runstate "github.com/lycaon/lycaon/internal/workflow/runstate"
)

// Phase exit kinds projected into the active-workflow inject.
const (
	PhaseExitKindProof         = "proof"
	PhaseExitKindReviewLoop    = "review_loop"
	PhaseExitKindHumanApproval = "human_approval"
	PhaseExitKindInvoke        = "invoke"
	PhaseExitKindTerminal      = "terminal"
)

// PhaseExitChoiceArm is one declared choice leave for inject teaching.
type PhaseExitChoiceArm struct {
	ID     string
	Label  string
	Actors []string
}

// CoordinatorMayFire reports whether the coordinator is a declared actor. No
// declared actors means any actor, matching the manifest default.
func (a PhaseExitChoiceArm) CoordinatorMayFire() bool {
	if len(a.Actors) == 0 {
		return true
	}
	for _, actor := range a.Actors {
		if actor == workflowdef.TransitionActorCoordinator {
			return true
		}
	}
	return false
}

// PhaseExitView is the leave recipe for the current phase. It carries facts
// only — the sentences an agent reads are written in the catalog, by
// guidance/active-workflow.md under "### Phase exit".
type PhaseExitView struct {
	ReviewWorkIDs    map[string]string
	Kind             string
	AdvanceAuthority string
	DepthParam       string
	// CoordinatorAdvances reports whether workflow_advance is the coordinator's
	// call on this phase, or the host's.
	CoordinatorAdvances bool
	// AdvancesOnGates reports whether the phase moves on once its gates pass. A
	// terminal phase has nowhere to go and a human approval phase waits for the
	// person.
	AdvancesOnGates bool
	// Repeats reports whether the run comes back to this phase when it advances.
	// The run decides it: a child run may leave where a root run repeats.
	Repeats bool
	// OpenGates are declared gates evaluated and not yet satisfied.
	OpenGates []string
	// DormantGates are event-scoped gates that have not activated. They are not
	// failures: the end of a worker's round activates them.
	DormantGates []string
	// UnreadGates are declared gates whose source could not be read, so they
	// neither passed nor failed.
	UnreadGates []string
	// CompleteWhen is a non-gate completion expression, when the phase declares one.
	CompleteWhen     string
	ReviewLoopKey    string
	ReviewLoopCap    int
	FollowupAttempts int
	// ReviewAgents is the verdict-owed reviewer roster: required_agents plus the
	// spawnable if_spawnable subset. A terminal verdict needs a succeeded task()
	// envelope from each.
	ReviewAgents      []string
	HumanApproval     bool
	InvokeWorkflowID  string
	ChoiceTransitions []PhaseExitChoiceArm
}

// PhaseGateSnapshot is the live evaluation of one phase gate leaf at projection time.
type PhaseGateSnapshot struct {
	ID        string
	Satisfied bool
	Dormant   bool
	// Unread marks a gate whose source could not be read.
	Unread bool
}

// ProjectPhaseExit derives phase controls from gates and the resolved reviewer roster.
// Nil gates remain open; an empty roster uses the phase declaration.
func ProjectPhaseExit(manifest workflowdef.Manifest, phase workflowdef.PhaseDef, gates []PhaseGateSnapshot, reviewAgents []string) PhaseExitView {
	auth := string(workflowdef.EffectiveAdvancePolicy(manifest, phase))
	out := PhaseExitView{
		AdvanceAuthority:    auth,
		CoordinatorAdvances: auth == string(api.AdvanceWhenGateMetCoordinator),
		DepthParam:          strings.TrimSpace(phase.DepthParam),
	}

	switch {
	case phase.Terminal:
		out.Kind = PhaseExitKindTerminal
	case phase.ReviewLoop != nil:
		out.Kind = PhaseExitKindReviewLoop
		out.AdvancesOnGates = true
		out.ReviewLoopKey = strings.TrimSpace(phase.ReviewLoop.EvidenceKey)
		out.ReviewLoopCap = phase.ReviewLoop.IterationCap
		if phase.ReviewLoop.FollowupAttempts > 0 {
			out.ReviewLoopCap = 0
		}
		out.FollowupAttempts = phase.ReviewLoop.FollowupAttempts
		if len(reviewAgents) == 0 {
			reviewAgents = runstate.DedupeReviewAgents(phase.ReviewLoop.RequiredAgents, phase.ReviewLoop.IfSpawnable)
		}
		out.ReviewAgents = append([]string(nil), reviewAgents...)
		if phase.ReviewLoop.AssignmentBinding == workflowdef.AssignmentBindingExplicit {
			out.ReviewWorkIDs = map[string]string{}
			for _, agent := range reviewAgents {
				out.ReviewWorkIDs[agent] = "review/" + url.PathEscape(agent)
			}
		}
	case phase.HumanApproval != nil:
		out.Kind = PhaseExitKindHumanApproval
		out.HumanApproval = true
	case phase.InvokeWorkflow != nil:
		out.Kind = PhaseExitKindInvoke
		out.AdvancesOnGates = true
		out.InvokeWorkflowID = strings.TrimSpace(phase.InvokeWorkflow.WorkflowID)
	default:
		out.Kind = PhaseExitKindProof
		out.AdvancesOnGates = true
		out.OpenGates = openProofGates(phase.Gates, gates)
		out.DormantGates = gateIDs(gates, func(g PhaseGateSnapshot) bool { return g.Dormant && !g.Satisfied })
		out.UnreadGates = gateIDs(gates, func(g PhaseGateSnapshot) bool { return g.Unread && !g.Dormant })
		if cw := strings.TrimSpace(phase.CompleteWhen); cw != "" &&
			cw != vocabulary.CompleteWhenGatesSatisfied && len(phase.Gates) == 0 {
			out.CompleteWhen = cw
		}
	}
	out.ChoiceTransitions = choiceExitArms(phase.Transitions)
	return out
}

// openProofGates returns unsatisfied active gates.
func openProofGates(declared []string, live []PhaseGateSnapshot) []string {
	if live == nil {
		out := make([]string, 0, len(declared))
		for _, g := range declared {
			if g = strings.TrimSpace(g); g != "" {
				out = append(out, g)
			}
		}
		return out
	}
	return gateIDs(live, func(g PhaseGateSnapshot) bool { return !g.Dormant && !g.Satisfied && !g.Unread })
}

func gateIDs(gates []PhaseGateSnapshot, in func(PhaseGateSnapshot) bool) []string {
	var out []string
	for _, g := range gates {
		if id := strings.TrimSpace(g.ID); id != "" && in(g) {
			out = append(out, id)
		}
	}
	return out
}

func choiceExitArms(edges []workflowdef.PhaseTransitionDef) []PhaseExitChoiceArm {
	if len(edges) == 0 {
		return nil
	}
	out := make([]PhaseExitChoiceArm, 0, len(edges))
	for _, edge := range edges {
		label := strings.TrimSpace(edge.Label)
		if label == "" {
			label = edge.ID
		}
		out = append(out, PhaseExitChoiceArm{
			ID:     edge.ID,
			Label:  label,
			Actors: append([]string(nil), edge.Actors...),
		})
	}
	return out
}

// InjectView snapshots phase exit facts for the prompt renderer.
func (exit PhaseExitView) InjectView() *inject.PhaseExitView {
	pe := &inject.PhaseExitView{
		Kind:                exit.Kind,
		ReviewWorkIDs:       exit.ReviewWorkIDs,
		DepthParam:          exit.DepthParam,
		CoordinatorAdvances: exit.CoordinatorAdvances,
		AdvancesOnGates:     exit.AdvancesOnGates,
		Repeats:             exit.Repeats,
		OpenGates:           append([]string(nil), exit.OpenGates...),
		DormantGates:        append([]string(nil), exit.DormantGates...),
		UnreadGates:         append([]string(nil), exit.UnreadGates...),
		CompleteWhen:        exit.CompleteWhen,
		ReviewLoopKey:       exit.ReviewLoopKey,
		ReviewLoopCap:       exit.ReviewLoopCap,
		FollowupAttempts:    exit.FollowupAttempts,
		ReviewAgents:        append([]string(nil), exit.ReviewAgents...),
		HumanApproval:       exit.HumanApproval,
		InvokeWorkflowID:    exit.InvokeWorkflowID,
	}
	if len(exit.ChoiceTransitions) > 0 {
		pe.ChoiceTransitions = make([]inject.PhaseExitChoiceArm, len(exit.ChoiceTransitions))
		for i, arm := range exit.ChoiceTransitions {
			pe.ChoiceTransitions[i] = inject.PhaseExitChoiceArm{
				ID:                 arm.ID,
				Label:              arm.Label,
				Actors:             append([]string(nil), arm.Actors...),
				CoordinatorMayFire: arm.CoordinatorMayFire(),
			}
		}
	}
	return pe
}
