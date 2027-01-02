package promptrender

import (
	"context"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/guidance/feedback"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	workflowpresentation "github.com/lycaon/lycaon/internal/workflow/presentation"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
)

// TestEveryWorkflowStepHoldsStatementsForItsRequiredTableChanges proves over
// every step of every stock workflow — strictly from declared operations and
// gates, never from wording — that a coordinator turn which may/must write a
// host record table in that step also holds an SQL statement for that table.
func TestEveryWorkflowStepHoldsStatementsForItsRequiredTableChanges(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	stock, err := loadStock()
	testutil.FailErr(t, "load stock", err)
	injRenderer, err := prompts.NewInjectRendererWithCatalog(stock.Catalog)
	testutil.FailErr(t, "inject renderer", err)
	gateCfg, err := feedback.LoadGateFeedbackCatalogWithCatalog(stock.Catalog)
	testutil.FailErr(t, "gate feedback catalog", err)
	wfReg, err := workflowdef.RegistryFromDirs("")
	testutil.FailErr(t, "workflow registry", err)
	pairs, err := cachedCoordinatorPairs()
	testutil.FailErr(t, "coordinator pairs", err)
	byBinding := boundRecipients(pairs)

	checkedSteps := 0
	for _, key := range sortedKeys(wfReg.All()) {
		m := wfReg.All()[key]
		var rows []inject.WorkflowPhaseRow
		for _, p := range m.PhaseDefs {
			rows = append(rows, inject.WorkflowPhaseRow{ID: p.ID, CompleteWhen: p.CompleteWhen, Next: p.Next, Terminal: p.Terminal})
		}
		for _, p := range m.PhaseDefs {
			b, err := hoststate.BindPhase(m, p)
			testutil.FailErr(t, "bind phase "+m.ID+"/"+p.ID, err)
			recipients := byBinding[b.Key()]
			var agentCR *coordRep
			for i := range recipients {
				if recipients[i].state.SessionMode == api.SessionCapabilityModeAgent {
					agentCR = &recipients[i]
					break
				}
			}
			if agentCR == nil {
				continue
			}
			checkedSteps++
			reader := agentCR.auth.Reader

			var required []recordrelations.Name
			addIfWritable := func(opID string, rel recordrelations.Name) {
				if reader.CanWriteRecordOperation(opID) {
					required = append(required, rel)
				}
			}
			if workflowdef.PhaseHasGate(p, "fanout_planned") {
				addIfWritable("fanout_legs.insert", recordrelations.FanoutLegs)
			}
			if workflowdef.PhaseHasGate(p, "worker_cycle_ready") || p.ReviewLoop != nil || reader.CanWriteRecordOperation("workers.insert") {
				addIfWritable("workers.insert", recordrelations.Workers)
			}
			for _, g := range p.Gates {
				if strings.HasPrefix(g, "evidence_passed:") {
					addIfWritable("verdicts.insert", recordrelations.Verdicts)
					break
				}
			}
			addIfWritable("blueprint_plans.insert", recordrelations.BlueprintPlans)
			addIfWritable("plan.insert", recordrelations.Plan)

			if len(required) == 0 {
				continue
			}

			// Assemble the turn's prompt blocks: standing tool procedures,
			// active workflow block, and phase guidance injects.
			var combined strings.Builder
			procBlock, err := inject.RenderToolProceduresBlock(ctx, injRenderer, "sess-wf", reader)
			testutil.FailErr(t, "tool procedures "+m.ID+"/"+p.ID, err)
			combined.WriteString(procBlock)
			combined.WriteByte('\n')

			exit := workflowpresentation.ProjectPhaseExit(m, p, nil, nil).InjectView()
			runCtx := agentCR.state.RunContext
			runCtx.WorkflowID, runCtx.WorkflowVersion, runCtx.CurrentPhase = m.ID, m.Version, p.ID
			runCtx.RunStatus = string(api.WorkflowRunStatusRunning)
			fr := inject.CoordinatorTurnFrame{
				RunContext: runCtx,
				Runtime:    inject.WorkflowRuntimeSnapshot{Phases: rows, PhaseExit: exit},
			}
			wfBlock, err := inject.RenderActiveWorkflowInject(ctx, injRenderer, reader, "sess-wf", fr, nil, nil, gateCfg)
			testutil.FailErr(t, "active workflow "+m.ID+"/"+p.ID, err)
			combined.WriteString(wfBlock)
			combined.WriteByte('\n')

			// Render phase-entered / phase-active guidance templates declared on the workflow.
			for _, inj := range m.Injects {
				if inj.Selector.Phase != "" && inj.Selector.Phase != p.ID {
					continue
				}
				if inj.Render == "" {
					continue
				}
				vars, err := prompts.Vars(reader, map[string]any{
					"workflow_id":      m.ID,
					"workflow_version": m.Version,
					"phase":            p.ID,
					"max_fanout_legs":  5,
					"fanout_plan":      "1. Area: **security-reviewer** [workflow_work_id=leg-1] — Trace boundary.",
				})
				testutil.FailErr(t, "vars "+m.ID+"/"+p.ID, err)
				rendered, err := injRenderer.Render(ctx, inj.Render, vars)
				testutil.FailErr(t, "render inject "+inj.Render, err)
				combined.WriteString(rendered)
				combined.WriteByte('\n')
			}
			// Also include the surface's own prompt (e.g. coordinator-mode-plan-execute).
			if agentCR.state.SurfaceID != "" {
				vars, err := prompts.Vars(reader, nil)
				testutil.FailErr(t, "surface vars "+m.ID+"/"+p.ID, err)
				if rendered, err := anchor.RenderInformWithReader(ctx, anchor.InjectSurfacePrompt,
					anchor.MatchContext{Surface: "coordinator", Profile: agentCR.state.SurfaceID, SessionID: "sess-wf"}, injRenderer, reader, vars); err == nil {
					combined.WriteString(rendered)
					combined.WriteByte('\n')
				}
			}

			offered := writtenTablesInText(combined.String())
			for _, rel := range required {
				if !offered[rel] {
					t.Errorf("workflow %s@%s phase %q (surface=%q, mode=%q) allows/requires writing %q, but its rendered turn holds no SQL write statement for %q (found writes: %v)",
						m.ID, m.Version, p.ID, agentCR.state.SurfaceID, reader.Selection().Mode, rel, rel, offered)
				}
			}
		}
	}
	if checkedSteps == 0 {
		t.Fatal("checked 0 workflow steps; expected stock workflows to be exercised")
	}
}

func writtenTablesInText(text string) map[recordrelations.Name]bool {
	out := map[recordrelations.Name]bool{}
	for _, at := range recordsCall.FindAllStringIndex(text, -1) {
		rest := text[at[1]:]
		statement := quotedSQL.FindStringSubmatch(rest)
		if statement == nil {
			statement = heredocSQL.FindStringSubmatch(rest)
		}
		if statement == nil {
			continue
		}
		if change, ok := readRecordChange(statement[1]); ok {
			out[change.relation] = true
		}
	}
	return out
}
