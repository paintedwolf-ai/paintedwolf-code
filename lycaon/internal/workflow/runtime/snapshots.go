package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/observability"
	workflowblueprintfiles "github.com/lycaon/lycaon/internal/workflow/blueprintfiles"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	workflowgates "github.com/lycaon/lycaon/internal/workflow/gates"
	workflowpresentation "github.com/lycaon/lycaon/internal/workflow/presentation"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/literaljson"
	"strings"
)

var workflowSnapshotLog = observability.LazyComponent("workflow_snapshot")

// Project projects state from one loaded workflow revision.
func (m *Snapshots) Project(
	ctx context.Context,
	active *api.WorkflowRun,
	manifest workflowdef.Manifest,
	vars map[string]any,
) (inject.WorkflowRuntimeSnapshot, error) {
	snap := inject.WorkflowRuntimeSnapshot{
		Topology:       strings.TrimSpace(manifest.Topology),
		WaitsForUnread: string(m.UnreadWaits.Of(active.ID)),
	}
	sess, err := SessionOfRun(ctx, m.Sessions, active)
	if err != nil {
		return snap, err
	}
	if manifest.Blueprint != nil || runstate.RunHasBlueprint(active) {
		if sess != nil {
			blueprintID := ""
			var frontmatter []string
			if manifest.Blueprint != nil {
				blueprintID = manifest.Blueprint.ID
				frontmatter = manifest.Blueprint.Frontmatter
			}
			fields := map[string]string{}
			rel := strings.TrimSpace(active.BlueprintPath)
			if rel != "" && sess.WorkspacePath != "" {
				if content, err := workflowblueprintfiles.ReadBlueprintFile(sess.WorkspacePath, rel); err == nil {
					fields = workflowblueprintfiles.ParsePlanBlueprintFrontmatter(content, frontmatter)
					snap.BlueprintBody = content
				}
			} else if rel != "" {
				if loaded, err := workflowblueprintfiles.LoadBlueprintView(sess.WorkspacePath, &workflowdef.BlueprintDef{
					ID:          blueprintID,
					Path:        rel,
					Frontmatter: frontmatter,
				}); err == nil {
					fields = loaded
				}
			}
			view := &inject.BlueprintView{
				Path: rel,
			}
			for _, key := range frontmatter {
				val := fields[key]
				if val == "" {
					if v, ok := runstate.DotPathString(vars, "artifact."+blueprintID+"."+key); ok {
						val = v
					}
				}
				if val != "" {
					view.Frontmatter = append(view.Frontmatter, inject.BlueprintField{Key: key, Value: val})
				}
			}
			snap.Blueprint = view
		}
	}
	if workflowdef.RunHasParent(active) && runstate.RunHasBlueprint(active) && manifest.Blueprint == nil {
		snap.BlueprintApproval = m.Approvals.InheritedApprovalSnapshot(ctx, active)
	}
	for _, phase := range manifest.PhaseDefs {
		if phase.ID != active.CurrentPhase || phase.ReviewLoop == nil || !phase.ReviewLoop.CarriesCoverage() {
			continue
		}
		facts, err := m.Coverage.CoverageFacts(ctx, active, manifest)
		if err != nil {
			snap.CoverageReview = "Coverage facts unavailable: " + err.Error()
		} else {
			verdicts, _ := workflowpresentation.ReviewVerdicts(ctx, m.Verdicts, active, manifest)
			prior := workflowpresentation.RunCoverageReview(verdicts)
			raw, marshalErr := json.Marshal(struct {
				Facts any `json:"facts"`
				Prior any `json:"prior_review,omitempty"`
			}{facts, prior})
			if marshalErr == nil {
				snap.CoverageReview = string(raw)
			}
		}
		break
	}
	var currentGates []workflowpresentation.PhaseGateSnapshot
	for _, id := range manifest.Phases {
		def, ok := manifest.PhaseForRun(active, id)
		if !ok {
			continue
		}
		row := inject.WorkflowPhaseRow{
			ID:                def.ID,
			CompleteWhen:      def.CompleteWhen,
			BindTopologyStage: def.BindTopologyStage,
			Terminal:          def.Terminal,
		}
		if next, ok := manifest.ResolveAdvanceTargetForRun(active, def.ID); ok {
			row.Next = next
		}
		gateSnaps := make([]workflowpresentation.PhaseGateSnapshot, 0, len(def.Gates))
		for _, gate := range def.Gates {
			gateSnaps = append(gateSnaps, m.gateSnapshot(ctx, sess, active, def, vars, gate))
		}
		for _, gs := range gateSnaps {
			row.Gates = append(row.Gates, inject.WorkflowGateState{
				ID:        gs.ID,
				Satisfied: gs.Satisfied,
				Dormant:   gs.Dormant,
				Unread:    gs.Unread,
			})
		}
		if def.ID == active.CurrentPhase {
			currentGates = gateSnaps
		}
		snap.Phases = append(snap.Phases, row)
	}
	// A frame is refused before it gets here when the run's phase is missing.
	if def, err := manifest.CurrentPhase(active); err == nil {
		snap.PhaseOwesReport = workflowdef.PhaseHasGate(def, "topology_report_delivered")
		snap.ReportDocumentEnabled = manifest.ReportEnabled() && snap.PhaseOwesReport
		snap.CloseoutRetries = def.CloseoutRetries
		snap.PhaseHumanApproval = def.HumanApproval != nil
		if brief := manifest.ReportBrief(); snap.ReportDocumentEnabled && brief != nil {
			snap.ReportRating = &inject.ReportRatingView{Question: brief.Question, Levels: strings.Join(brief.LevelLabels(), ", "), Dimensions: brief.DimensionIDs(), Questions: brief.PromptText()}
		}
		if plan, found := runstate.FanoutPlanForPhase(vars, def); found {
			snap.FanoutPlan = runstate.FormatFanoutPlan(plan)
			if coverage, ok := vars["fanout_coverage"]; ok {
				if data, err := literaljson.Marshal(coverage); err == nil {
					snap.FanoutPlan += "\n" + string(data)
				}
			}
		}
		var reviewAgents []string
		if def.ReviewLoop != nil {
			var captured bool
			reviewAgents, captured = runstate.EffectiveReviewAgents(active.CurrentPhase, *def.ReviewLoop, vars)
			if !captured {
				reviewAgents = runstate.ReviewLoopDeclaredAgents(*def.ReviewLoop)
			}
		}
		exit := workflowpresentation.ProjectPhaseExit(manifest, def, currentGates, reviewAgents)
		snap.PhaseExit = exit.InjectView()
	}
	return snap, nil
}

// SessionOfRun reads the chat a run belongs to, nil when it names none.
func SessionOfRun(ctx context.Context, sessions Sessions, run *api.WorkflowRun) (*api.Session, error) {
	if sessions == nil || run == nil || run.SessionID == "" {
		return nil, nil
	}
	sess, err := sessions.Get(ctx, run.SessionID)
	if err != nil {
		return nil, runstate.Unread("chat of workflow run", err)
	}
	return sess, nil
}

// gateSnapshot evaluates a gate as advancing does. A gate whose evidence cannot
// be read is neither met nor owed.
func (m *Snapshots) gateSnapshot(ctx context.Context, sess *api.Session, run *api.WorkflowRun, def workflowdef.PhaseDef, vars map[string]any, gate string) workflowpresentation.PhaseGateSnapshot {
	out := workflowpresentation.PhaseGateSnapshot{ID: gate}
	if gate = strings.TrimSpace(gate); gate == "" {
		out.Satisfied = true
		return out
	}
	if m.Registry == nil {
		out.Satisfied = workflowgates.SatisfiedInVars(vars, gate)
		return out
	}
	ec := conditions.EvalContextFromRun(ctx, sess, run, vars)
	ec.Phase = def.ID
	ec.PhaseDeclaresHumanApproval = def.HumanApproval != nil
	ec.BindTopologyStage = def.BindTopologyStage
	ec.BindParallelGroup = append([]string(nil), def.BindParallelGroup...)
	applicable, applicableErr := m.Registry.Applicable(gate, ec)
	satisfied, err := m.Registry.Evaluate(gate, ec)
	if conditions.IsUnknownCondition(err) {
		satisfied, err = workflowgates.SatisfiedInVars(vars, gate), nil
	}
	if conditions.IsUnknownCondition(applicableErr) {
		applicable, applicableErr = true, nil
	}
	if err = errors.Join(applicableErr, err); err != nil {
		workflowSnapshotLog.Warn("workflow gate unreadable", "run_id", run.ID, "gate", gate, "error", err)
		out.Unread = true
		return out
	}
	out.Satisfied, out.Dormant = satisfied, !applicable
	return out
}

type Snapshots struct {
	Sessions  Sessions
	Registry  *conditions.ConditionRegistry
	Approvals ApprovalState
	Coverage  CoverageFacts
	Verdicts  workflowpresentation.ReviewEvidenceLister
	// UnreadWaits says which runs wait for data that cannot be read.
	UnreadWaits *runstate.UnreadWaits
}
