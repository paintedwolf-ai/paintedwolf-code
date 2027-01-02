package workflow

import (
	"context"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/workflow/catalog"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	workflowgates "github.com/lycaon/lycaon/internal/workflow/gates"
	"github.com/lycaon/lycaon/internal/workflow/lifecycle"
	workflowphases "github.com/lycaon/lycaon/internal/workflow/phases"
	workflowreview "github.com/lycaon/lycaon/internal/workflow/review"
	runstate "github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

type reportSettlement int

const (
	reportUnsettled reportSettlement = iota
	reportAccepted
	reportNotAccepted
)

// MaybeDeliverTopologyReport settles the report phase on a committed report:
// an accepted one satisfies topology_report_delivered and advances committed
// gates, and one stored with document defects fails the run as not accepted.

type TranscriptReader interface {
	GetMessages(context.Context, string) ([]api.Message, error)
}
type ReportTranscript interface {
	TranscriptReader
	GetMessage(context.Context, string, string) (api.Message, error)
}

type Reports struct {
	Coverage        *workflowreview.Coverage
	Verdicts        *workflowreview.Verdicts
	Runs            runstate.RunsRepository
	TranscriptStore ReportTranscript
	Resolver        *catalog.Resolver
	Vars            *runstate.Variables
	Controls        *lifecycle.Commands
	Phases          *workflowphases.Service
}

func (m *Reports) MaybeDeliverTopologyReport(ctx context.Context, sessionID, messageID string) error {
	_, err := m.deliverTopologyReport(ctx, sessionID, messageID)
	return err
}

func (m *Reports) deliverTopologyReport(ctx context.Context, sessionID, messageID string) (bool, error) {
	if m == nil || strings.TrimSpace(sessionID) == "" || strings.TrimSpace(messageID) == "" {
		return false, nil
	}
	message, err := m.TranscriptStore.GetMessage(ctx, sessionID, messageID)
	if err != nil {
		return false, err
	}
	active, err := m.Runs.ActiveBySession(ctx, sessionID)
	if err != nil || active == nil {
		return false, err
	}
	manifest, err := m.Resolver.ForRun(ctx, active)
	if err != nil {
		return false, err
	}
	settled, phase := reportUnsettled, ""
	beforePhase, beforeStatus := active.CurrentPhase, active.Status
	gateChanged := false
	if _, err := m.Vars.Stamp(ctx, active.ID, func(ctx context.Context, run *api.WorkflowRun, vars map[string]any) (map[string]any, bool, error) {
		settled = reportUnsettled
		gateChanged = false
		beforePhase, beforeStatus = run.CurrentPhase, run.Status
		def, err := manifest.CurrentPhase(run)
		if err != nil {
			return nil, false, err
		}
		if !workflowdef.PhaseDeliversReport(def) ||
			run.Status != api.WorkflowRunStatusRunning || !ReportPhaseCompletion(message, run, manifest) {
			return nil, false, nil
		}
		phase = run.CurrentPhase
		hasFatal := false
		for _, defect := range message.CompletionReport.Defects {
			if guidance.IsFatalReportDefect(string(defect.Code)) {
				hasFatal = true
				break
			}
		}
		if hasFatal {
			settled = reportNotAccepted
			return nil, false, nil
		}
		settled = reportAccepted
		if workflowgates.SatisfiedInVars(vars, "topology_report_delivered") {
			return nil, false, nil
		}
		gateChanged = true
		return runstate.SatisfyGateInVars(vars, "topology_report_delivered"), true, nil
	}); err != nil {
		return false, err
	}
	switch settled {
	case reportNotAccepted:
		failed, err := m.Controls.Fail(ctx, active.ID, reportNotAcceptedFailure(message.CompletionReport.Defects, phase))
		if err != nil {
			return false, err
		}
		return failed != nil && (failed.Status != beforeStatus || failed.CurrentPhase != beforePhase), nil
	case reportAccepted:
		// Entering done stamps terminal completion for the next hop.
		after, err := m.Phases.TryAutoAdvanceThroughCommittedGates(ctx, active.ID, len(manifest.Phases))
		if err != nil {
			return gateChanged, err
		}
		advanced := after != nil && (after.CurrentPhase != beforePhase || after.Status != beforeStatus)
		return gateChanged || advanced, nil
	default:
		return false, nil
	}
}

func reportNotAcceptedFailure(defects []api.CompletionReportDefect, phase string) api.WorkflowFailure {
	requirements := "requirement"
	if len(defects) != 1 {
		requirements = "requirements"
	}
	return api.WorkflowFailure{
		Code: runstate.ReportNotAcceptedFailureCode,
		Message: fmt.Sprintf("The report still failed %d document %s when its repairs ran out. It was stored with what it is missing.",
			len(defects), requirements),
		Phase: phase,
	}
}

// ReportPhaseCompletion binds delivery to a committed completion of this phase. A
// reply that had nothing to cite is published but delivers no phase's report.
// Workflows without document output still require their ordinary grounded reply.
// A reply that had nothing to cite is published but delivers no report.
func ReportPhaseCompletion(message api.Message, run *api.WorkflowRun, manifest workflowdef.Manifest) bool {
	if message.Role != api.MessageRoleAssistant || message.Kind != api.MessageKindCompletionReport ||
		message.Grounding == nil || message.Grounding.EvidenceOptional || message.WorkflowRunID != run.ID ||
		(message.DraftStatus != "" && message.DraftStatus != api.DraftStatusCommitted) ||
		(message.Visibility != "" && message.Visibility != api.MessageVisibilityTranscript) {
		return false
	}
	meta := message.CompletionReport
	if meta == nil || meta.Phase != run.CurrentPhase {
		return false
	}
	if manifest.ReportEnabled() {
		return meta.Scope == api.CompletionReportScopeRun
	}
	return meta.Scope == api.CompletionReportScopePhase
}

// RecoverReportDelivery finishes a committed closeout after process loss.
// It reports progressed only when delivery changed the run (gate newly
// satisfied, phase changed, or status changed).
func (m *Reports) RecoverReportDelivery(ctx context.Context, run *api.WorkflowRun) (bool, error) {
	manifest, err := m.Resolver.ForRun(ctx, run)
	if err != nil {
		return false, err
	}
	phase, err := manifest.CurrentPhase(run)
	if err != nil {
		return false, err
	}
	if !workflowdef.PhaseDeliversReport(phase) {
		return false, nil
	}
	messages, err := m.TranscriptStore.GetMessages(ctx, run.SessionID)
	if err != nil {
		return false, err
	}
	for i := len(messages) - 1; i >= 0; i-- {
		if ReportPhaseCompletion(messages[i], run, manifest) {
			return m.deliverTopologyReport(ctx, run.SessionID, messages[i].ID)
		}
	}
	return false, nil
}
