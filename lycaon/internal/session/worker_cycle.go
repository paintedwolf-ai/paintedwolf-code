package session

import (
	"context"

	"github.com/lycaon/lycaon/internal/coordinator/assembly"
	"github.com/lycaon/lycaon/internal/session/projectcontrol"
	"github.com/lycaon/lycaon/internal/session/promptsource"
	"github.com/lycaon/lycaon/internal/session/scope"
	"github.com/lycaon/lycaon/internal/session/turnguards"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/session/workerresults"
	"github.com/lycaon/lycaon/internal/session/workerworkspace"
	"github.com/lycaon/lycaon/internal/spawn"
	"github.com/lycaon/lycaon/pkg/api"
)

// WorkerCycleTasks reads worker jobs for coordinator cycle guards, outcome
// bridging, project control, workspace admission and database assignment.
type WorkerCycleTasks interface {
	ListBySession(ctx context.Context, projectID, sessionID string, status ...api.WorkerStatus) ([]api.WorkerTask, error)
	ListPendingOutcomes(ctx context.Context) ([]api.WorkerTask, error)
	workerworkspace.Tasks
	projectcontrol.Workers
	scope.DatabaseWorkers
}

// SetWorkerRounds sets the policy that bounds worker rounds and their notices.
func (m *Host) SetWorkerRounds(policy spawn.RoundPolicy) {
	if m != nil {
		m.Coordinator.Nudging.Rounds = policy
	}
}

// SetWorkerQueue wires the worker job ledger for coordinator worker-cycle
// guards: tasks answers every read, progress records worker progress on its
// job, and investigations applies reviewed transfers.
func (m *Host) SetWorkerQueue(tasks WorkerCycleTasks, progress promptsource.WorkerProgressPublisher, investigations workerresults.InvestigationAssignments, branches workerworkspace.Branches) {
	if m != nil {
		m.Coordinator.Tools.Workers = tasks
		m.Coordinator.Nudging.Workers = tasks
		m.Coordinator.Nudging.Progress = progress
		m.Coordinator.Loop.Workers = tasks

		m.RewindRuntime.Workers = tasks
		m.Observations.SetWorkers(tasks)
		m.ProjectControl.SetWorkers(tasks)
		m.Coordinator.Guards.SetWorkers(tasks)
		m.Verification.Evidence.SetWorkers(tasks)
		m.Runner.Settlement.SetWorkers(tasks)
		m.Coordinator.Batch.SetWorkers(tasks)
		m.Workers.State.SetWorkers(tasks)
		m.Verification.SetWorkers(tasks)
		if m.Workers.Rejections != nil {
			m.Workers.Rejections.SetSources(m.Coordinator.Context.Sessions, tasks)
		}
		m.Workspace.BindDatabaseWorkers(tasks)
		m.Workers.Cards.SetQueue(tasks)
		m.Workers.Cards.SetInvestigations(tasks, investigations)
		m.Workers.Summaries.SetTasks(tasks)
		m.Workers.Results.SetWorkers(tasks)
		m.Workers.Workspaces.SetTasks(tasks)
		m.Workers.Workspaces.SetBranches(branches)
		if m.ToolContext != nil {
			m.ToolContext.SetWorkers(tasks)
		}
		m.Coordinator.Guidance.SetWorkers(tasks)
		m.Coordinator.ProgressClosure.SetTasks(tasks)
		m.Coordinator.Loading.SetWorkers(tasks)
		m.Runner.Transcript.SetWorkers(tasks)
	}
}

// SetWorkerNames sets how a job is traced to the worker whose round it runs,
// for waits and coordinator notices that address workers by name.
func (m *Host) SetWorkerNames(names workercompletion.WorkerNames) {
	if m == nil {
		return
	}
	if m.Coordinator.Loop != nil {
		m.Coordinator.Loop.WorkerNames = names
	}
	if m.Workers.Results != nil {
		m.Workers.Results.SetWorkerNames(names)
	}
	if m.Workers.Summaries != nil {
		m.Workers.Summaries.SetWorkerNames(names)
	}
	if m.Workers.Cancellations != nil {
		m.Workers.Cancellations.SetWorkerNames(names)
	}
	if m.Workers.Cards != nil {
		m.Workers.Cards.SetWorkerNames(names)
	}
	if m.Coordinator.Workers != nil {
		m.Coordinator.Workers.Names = names
	}
	if m.ProjectControl != nil {
		m.ProjectControl.SetWorkerNames(names)
	}
	if m.Workers.Workspaces != nil {
		m.Workers.Workspaces.SetWorkerNames(names)
	}
}

// SetWorkerResultNotices sets how a settled round is described in its
// coordinator's notice.
func (m *Host) SetWorkerResultNotices(notices workeroutcomes.ResultNotices) {
	if m == nil || m.Workers.Results == nil {
		return
	}
	m.Workers.Results.SetResultNotices(notices)
}

// SetWorkerResultFacts sets the lightweight live lookup of a round's
// disposition and acknowledgement state for wake/kick obligation checks.
func (m *Host) SetWorkerResultFacts(facts workeroutcomes.ResultFactsLookup) {
	if m == nil || m.Workers.Results == nil {
		return
	}
	m.Workers.Results.SetResultFacts(facts)
}

// SetJobNames sets how closeout refusals name a pending job's worker and result.
func (m *Host) SetJobNames(names turnguards.JobNames) {
	if m != nil && m.Coordinator.Guards != nil {
		m.Coordinator.Guards.SetJobNames(names)
	}
}

// SetWorkerResults sets how a worker name resolves to its latest result for
// the checklist latch.
func (m *Host) SetWorkerResults(results turnguards.LatestResultJobs) {
	if m != nil && m.Coordinator.Guards != nil {
		m.Coordinator.Guards.SetWorkerResults(results)
	}
}

// SetResultJobs sets how a result handle resolves to its job.
func (m *Host) SetResultJobs(results turnguards.ResultJobs) {
	if m != nil && m.Coordinator.Guards != nil {
		m.Coordinator.Guards.SetResultJobs(results)
	}
}

// SetWorkerFacts sets the worker records/facts port used by the shared
// parent worker reading.
func (m *Host) SetWorkerFacts(facts workeroutcomes.WorkerFactsPort) {
	if m != nil && m.Workers.State != nil {
		m.Workers.State.SetWorkerFacts(facts)
	}
}

// SetBoundedWorkerLedger sets the parent-scoped unresolved read store for the
// shared parent worker reading.
func (m *Host) SetBoundedWorkerLedger(bounded workeroutcomes.BoundedParentLedger) {
	if m != nil && m.Workers.State != nil {
		m.Workers.State.SetBoundedLedger(bounded)
	}
}

// SetDeliveredWorkers sets how surface selection counts delivered workers.
func (m *Host) SetDeliveredWorkers(count workeroutcomes.DeliveredWorkers) {
	if m != nil && m.Workers.State != nil {
		m.Workers.State.SetDeliveredWorkers(count)
	}
}

// SetDeliveredWorkerIDs sets how surface selection lists delivered worker result job IDs.
func (m *Host) SetDeliveredWorkerIDs(list workeroutcomes.DeliveredWorkerIDs) {
	if m != nil && m.Workers.State != nil {
		m.Workers.State.SetDeliveredWorkerIDs(list)
	}
}

// SetWorkerAffordances sets how per-turn tool planning derives transient worker controls.
func (m *Host) SetWorkerAffordances(fn workeroutcomes.WorkerAffordances) {
	if m != nil && m.Workers.State != nil {
		m.Workers.State.SetWorkerAffordances(fn)
	}
}

// SetWorkerRoundFacts sets the worker-records reader for per-worker coordinator
// need and open-change derivation.
func (m *Host) SetWorkerRoundFacts(read workeroutcomes.WorkerRoundsReader) {
	if m != nil && m.Workers.State != nil {
		m.Workers.State.SetWorkerRounds(read)
	}
}

// SetWorkerRoster sets how a coordinator's request lists its workers.
func (m *Host) SetWorkerRoster(roster assembly.WorkerRosterSource) {
	if m == nil || m.Coordinator.Assembly == nil {
		return
	}
	m.Coordinator.Assembly.WorkerRoster = roster
}

// WorkerMessages places a worker's instructions in its conversation and tells
// both sides what is waiting for them.
type WorkerMessages interface {
	assembly.MessageDeliveryRecorder
	TakeInstructions(ctx context.Context, sessionID string) ([]api.Message, error)
}

// SetWorkerMessages sets how messages between a coordinator and its workers
// reach their requests.
func (m *Host) SetWorkerMessages(delivery WorkerMessages) {
	if m == nil || m.Coordinator.Assembly == nil || m.Coordinator.Inbox == nil {
		return
	}
	m.Coordinator.Assembly.MessageDelivery = delivery
	m.Coordinator.Inbox.Instructions = delivery.TakeInstructions
}

// SetRecordReads sets what settles the records that requests carried by query.
func (m *Host) SetRecordReads(reads assembly.RecordReadRecorder) {
	if m == nil || m.Coordinator.Assembly == nil {
		return
	}
	m.Coordinator.Assembly.RecordReads = reads
}

// SetWatchDelivery sets how watch observations are reserved and committed per request.
func (m *Host) SetWatchDelivery(delivery assembly.WatchDeliveryRecorder) {
	if m == nil || m.Coordinator.Assembly == nil {
		return
	}
	m.Coordinator.Assembly.WatchDelivery = delivery
}
