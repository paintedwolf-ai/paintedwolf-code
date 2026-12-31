package anchor

import (
	"strings"

	"github.com/lycaon/lycaon/internal/anchorcatalog"
)

// ID is a catalog Anchor id (dotted lifecycle name).
type ID string

// Named consts are Emit conveniences; anchor membership is defined by
// anchors/catalog.yaml (anchorcatalog.InstallFile), and every const must appear there.
const (
	GateBlocked                   ID = "gate.blocked"
	ComposeDone                   ID = "compose.done"
	LegFinished                   ID = "leg.finished"
	WorkerTaskFinished            ID = "worker.task.finished"
	PhaseAdvanced                 ID = "phase.advanced"
	ReviewLoopContinue            ID = "review_loop.continue"
	ReviewLoopDecide              ID = "review_loop.decide"
	FeedbackPending               ID = "feedback.pending"
	FeedbackReceived              ID = "feedback.received"
	WorkerTaskStarted             ID = "worker.task.started"
	WaitTimerFired                ID = "wait.timer.fired"
	OverlayPromoteComplete        ID = "overlay.promote.complete"
	ScanFinished                  ID = "scan.finished"
	ScanDelta                     ID = "scan.delta"
	WatchFired                    ID = "watch.fired"
	ProcessFinished               ID = "process.finished"
	ProcessRefused                ID = "process.refused"
	WorkerRoundNotice             ID = "worker.round.notice"
	WorkerMessageReceived         ID = "worker.message.received"
	WorkerPrerequisiteBlocked     ID = "worker.prerequisite.blocked"
	CoordinatorCloseout           ID = "coordinator.closeout"
	CoordinatorCitationGrounding  ID = "coordinator.citation.grounding"
	CoordinatorReportDocument     ID = "coordinator.report.document"
	CoordinatorPresentationRepair ID = "coordinator.presentation.repair"
	ProjectRootsChanged           ID = "project.roots.changed"
	ProjectPostureChanged         ID = "project.posture.changed"
	SessionAgentEnabled           ID = "session.mode.agent_enabled"
	ProjectRootDetachCanceled     ID = "project.root.detach_canceled"
	WorkerCloseout                ID = "worker.closeout"
	WorkerCancelCloseout          ID = "worker.cancel.closeout"
	WorkerCitationGrounding       ID = "worker.citation.grounding"
	ProgressMissing               ID = "progress.missing"
	ProgressStale                 ID = "progress.stale"
	PhaseExitRequired             ID = "phase.exit_required"
	AuthzSealFailed               ID = "authz.seal_failed"
	TurnCloseout                  ID = "turn.closeout"
	TurnIterationsLow             ID = "turn.iterations.low"
	TurnSurveyStreak              ID = "turn.survey.streak"
	TurnSpendRunwayLow            ID = "turn.spend.runway_low"
	TurnSpendSoftStop             ID = "turn.spend.soft_stop"
	OutboundSecretWithheld        ID = "outbound.secret.withheld"
	LoopWake                      ID = "loop.wake"
	BoardChanged                  ID = "board.changed"
	PhaseEntered                  ID = "phase.entered"
	InjectActiveWorkflow          ID = "inject.active_workflow"
	InjectWorkerBoard             ID = "inject.worker_board"
	InjectWorkerLeg               ID = "inject.worker_leg"
	InjectAgentsMD                ID = "inject.agents_md"
	InjectTransition              ID = "inject.transition"
	InjectExecutionState          ID = "inject.execution_state"
	InjectTurnState               ID = "inject.turn_state"
	InjectCommandJobs             ID = "inject.command_jobs"
	InjectWorkerMessages          ID = "inject.worker_messages"
	InjectWorkerCharter           ID = "inject.worker_charter"
	InjectWorkerRound             ID = "inject.worker_round"
	InjectWorkerContinuation      ID = "inject.worker_continuation"
	InjectToolProcedures          ID = "inject.tool_procedures"
	InjectSkillProcedure          ID = "inject.skill_procedure"
	InjectSkillPointer            ID = "inject.skill_pointer"
	InjectSourceChanges           ID = "inject.source_changes"
	InjectViewContext             ID = "inject.view_context"
	InjectSynthesisEvidence       ID = "inject.synthesis_evidence"
	InjectImplementSpawn          ID = "inject.implement_spawn"
	InjectBlueprint               ID = "inject.blueprint"
	InjectWorkerTaskAssignment    ID = "inject.worker_task_assignment"
	InjectWorkerTaskPreamble      ID = "inject.worker_task_preamble"
	InjectScanGuidance            ID = "inject.scan_guidance"
)

// ParseID accepts a catalog dotted id or a current Binding.render identifier.
// Requires anchorcatalog.InstallFile.
func ParseID(s string) (ID, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", false
	}
	if !anchorcatalog.Loaded() {
		return "", false
	}
	if anchorcatalog.Has(s) {
		return ID(s), true
	}
	if r := DefaultRegistry(); r != nil {
		if a, ok := r.LookupRender(s); ok && anchorcatalog.Has(string(a)) {
			return a, true
		}
	}
	return "", false
}

// InformRender returns the Binding.render stem for id (empty if unknown).
func InformRender(id ID) string {
	if r := DefaultRegistry(); r != nil {
		return r.InformRender(id)
	}
	return ""
}

// SameInform reports whether queued/pending kickID refers to the same inform Anchor.
func SameInform(kickID string, id ID) bool {
	kickID = strings.TrimSpace(kickID)
	if kickID == "" || id == "" {
		return false
	}
	a, ok := ParseID(kickID)
	return ok && a == id
}

// String returns the catalog id.
func (id ID) String() string { return string(id) }

// AboutRunningWorker reports a wake that concerns a worker job that is still
// running: it is actionable before the job settles and resumes a wait on
// that job without satisfying it.
func AboutRunningWorker(id ID) bool {
	return anchorcatalog.HasLoopWake(string(id), anchorcatalog.LoopWakeRunningWorker)
}

// ActsBesideWorkers reports a wake that does not wait for the session's
// workers to settle.
func ActsBesideWorkers(id ID) bool {
	return AboutRunningWorker(id) || anchorcatalog.HasLoopWake(string(id), anchorcatalog.LoopWakeBesideWorkers)
}
