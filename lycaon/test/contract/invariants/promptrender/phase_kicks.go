package promptrender

import (
	"context"
	"fmt"
	"maps"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/toolvocab/toolvocabtest"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	workflowpresentation "github.com/lycaon/lycaon/internal/workflow/presentation"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
)

// phaseEvent is one workflow-event kick the host delivers on a bound phase.
type phaseEvent struct {
	render   string
	variants []map[string]any
}

// phaseKicks renders each workflow-event kick on the stock recipients bound
// to a phase the host delivers it on: the manifest's phase.entered injects,
// phase.exit_required where the phase's exit leaves advancing to the
// coordinator, and the review-loop kicks on review-loop phases. Further
// fixtures run on build posture.
func (k *kickSweep) phaseKicks(ctx context.Context, wfReg *workflowdef.Registry, anchorReg *anchor.Registry, reps []coordRep) error {
	byBinding := boundRecipients(reps)
	for _, wfKey := range sortedKeys(wfReg.All()) {
		m := wfReg.All()[wfKey]
		for _, p := range m.PhaseDefs {
			b, err := hoststate.BindPhase(m, p)
			if err != nil {
				return err
			}
			for _, ev := range phaseEvents(ctx, m, p, b, anchorReg) {
				for _, cr := range byBinding[b.Key()] {
					if err := k.phaseKick(ctx, wfKey, p.ID, ev, cr); err != nil {
						return err
					}
				}
			}
		}
	}
	return nil
}

// boundRecipients groups the recipients of reps whose catalog keeps every
// stock pack by the phase binding their state carries, one per distinct
// authority and reader.
func boundRecipients(reps []coordRep) map[string][]coordRep {
	out := map[string][]coordRep{}
	seen := map[string]bool{}
	for _, cr := range reps {
		b := cr.state.PhaseBinding
		if b == nil || cr.state.Overlay.RemovedPackID != "" {
			continue
		}
		key := b.Key() + "|" + cr.auth.Digest + "|" + cr.auth.Reader.Fingerprint()
		if seen[key] {
			continue
		}
		seen[key] = true
		out[b.Key()] = append(out[b.Key()], cr)
	}
	return out
}

func phaseEvents(ctx context.Context, m workflowdef.Manifest, p workflowdef.PhaseDef, b hoststate.PhaseBinding, anchorReg *anchor.Registry) []phaseEvent {
	var out []phaseEvent
	for _, in := range m.Injects {
		if in.On == "phase.entered" && in.Selector.Phase != nil && *in.Selector.Phase == p.ID {
			out = append(out, phaseEvent{render: in.Render, variants: phaseKickVariants(ctx)})
		}
	}
	exit := workflowpresentation.ProjectPhaseExit(m, p, nil, nil).InjectView()
	if phaseExitRequiredOnPassedGates(m, p, b, exit) {
		out = append(out, phaseEvent{
			render:   anchorReg.InformRender(anchor.PhaseExitRequired),
			variants: []map[string]any{{"workflow_id": m.ID, "phase_id": p.ID}},
		})
	}
	if p.ReviewLoop != nil {
		for _, id := range []anchor.ID{anchor.ReviewLoopContinue, anchor.ReviewLoopDecide} {
			out = append(out, phaseEvent{render: anchorReg.InformRender(id), variants: []map[string]any{{}}})
		}
	}
	return out
}

// phaseExitRequiredOnPassedGates evaluates the host's exit-required decision
// for p once every gate it declares has passed.
func phaseExitRequiredOnPassedGates(m workflowdef.Manifest, p workflowdef.PhaseDef, b hoststate.PhaseBinding, exit *inject.PhaseExitView) bool {
	row := inject.WorkflowPhaseRow{ID: p.ID}
	for _, g := range p.Gates {
		row.Gates = append(row.Gates, inject.WorkflowGateState{ID: g, Satisfied: true})
	}
	return inject.WorkflowEvaluation(inject.CoordinatorTurnFrame{
		RunContext: api.CoordinatorRunContext{
			WorkflowID: m.ID, CurrentPhase: p.ID, RunStatus: string(api.WorkflowRunStatusRunning),
			AdvanceWhenGateMet: b.Advance,
		},
		Runtime: inject.WorkflowRuntimeSnapshot{Phases: []inject.WorkflowPhaseRow{row}, PhaseExit: exit},
	}).CoordinatorPhaseExitRequired()
}

// restrictedConsumerEvidenceDigest matches formatWorkerCitationDigest's actual
// output shape delivered via compileReviewLoopDigest to a restricted consumer.
const restrictedConsumerEvidenceDigest = "## scout citations\n- main.go:1 — package main"

func (k *kickSweep) phaseKick(ctx context.Context, wfKey, phaseID string, ev phaseEvent, cr coordRep) error {
	for vIdx, pv := range ev.variants {
		if vIdx > 0 && cr.state.Posture != api.SessionPostureBuild {
			continue
		}
		data := maps.Clone(pv)
		if _, has := data["evidence_digest"]; has && !cr.auth.Reader.Mints()["read"] {
			data["evidence_digest"] = restrictedConsumerEvidenceDigest
		}
		if err := prompts.MergeCoordinatorKickVarsForTools(data, cr.auth.Reader); err != nil {
			return err
		}
		text, rKey, err := k.render(ctx, "phasekick:", ev.render, cr.auth.Reader, data)
		if err != nil {
			return err
		}
		label := fmt.Sprintf("%s phase %s kick %s (%s)", wfKey, phaseID, ev.render, cr.state.ID)
		checkClaimsCached(k.cache, rKey, cr.auth.Digest, k.report, func() []string {
			return checkClaimsOnce(k.s, label, text, cr.auth, cr.state.SessionMode, cr.state.Posture, toolvocabtest.SubjectSelfNow(), nil, nil, nil, true)
		})
	}
	return nil
}
