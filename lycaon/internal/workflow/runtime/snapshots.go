package runtime

import (
	"context"
	"encoding/json"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	workflowblueprintfiles "github.com/lycaon/lycaon/internal/workflow/blueprintfiles"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	workflowphases "github.com/lycaon/lycaon/internal/workflow/phases"
	workflowpresentation "github.com/lycaon/lycaon/internal/workflow/presentation"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/literaljson"
	"strings"
)

// Project projects state from one loaded workflow revision.
func (m *Snapshots) Project(
	ctx context.Context,
	active *api.WorkflowRun,
	manifest workflowdef.Manifest,
	vars map[string]any,
) inject.WorkflowRuntimeSnapshot {
	snap := inject.WorkflowRuntimeSnapshot{
		Topology:       strings.TrimSpace(manifest.Topology),
		WaitsForUnread: string(m.UnreadWaits.Of(active.ID)),
	}
	if manifest.Blueprint != nil || runstate.RunHasBlueprint(active) {
		if sess, err := m.Sessions.Get(ctx, active.SessionID); err == nil && sess != nil {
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
	phaseIDs := make([]string, 0, len(manifest.PhaseDefs))
	seenPhases := make(map[string]struct{}, len(manifest.PhaseDefs))
	for _, id := range manifest.Phases {
		if _, dup := seenPhases[id]; !dup {
			seenPhases[id] = struct{}{}
			phaseIDs = append(phaseIDs, id)
		}
	}
	for _, def := range manifest.PhaseDefs {
		if def.ID == "" {
			continue
		}
		if _, dup := seenPhases[def.ID]; !dup {
			seenPhases[def.ID] = struct{}{}
			phaseIDs = append(phaseIDs, def.ID)
		}
	}
	for _, id := range phaseIDs {
		def, ok := manifest.PhaseForRun(active, id)
		if !ok {
			continue
		}
		row := inject.WorkflowPhaseRow{
			ID:                def.ID,
			CompleteWhen:      def.CompleteWhen,
			BindTopologyStage: def.BindTopologyStage,
			HostStartsWorkers: def.TopologyBound(),
			Terminal:          def.Terminal,
		}
		if next, ok := manifest.ResolveAdvanceTargetForRun(active, def.ID); ok {
			row.Next = next
		}
		gates := m.Checks.PhaseGates(ctx, active, def, vars)
		gateSnaps := make([]workflowpresentation.PhaseGateSnapshot, 0, len(gates))
		for _, check := range gates {
			gate := workflowpresentation.PhaseGateSnapshot{
				ID:        check.ID,
				Satisfied: check.State == workflowphases.CheckMet,
				Unread:    check.State == workflowphases.CheckUnknown,
				Dormant:   check.Dormant,
			}
			gateSnaps = append(gateSnaps, gate)
			row.Gates = append(row.Gates, inject.WorkflowGateState(gate))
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
		snap.PhaseRequireThreatModel = def.Fanout.RequireThreatModel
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
		if next, ok := manifest.ResolveAdvanceTargetForRun(active, def.ID); ok {
			exit.Repeats = next == def.ID
		}
		snap.PhaseExit = exit.InjectView()
	}
	return snap
}

type Snapshots struct {
	Sessions  Sessions
	Checks    PhaseChecks
	Approvals ApprovalState
	Coverage  CoverageFacts
	Verdicts  workflowpresentation.ReviewEvidenceLister
	// UnreadWaits says which runs wait for data that cannot be read.
	UnreadWaits *runstate.UnreadWaits
}
