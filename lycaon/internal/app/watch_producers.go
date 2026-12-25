package app

import (
	"context"
	"log/slog"
	"strings"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/repochange"
	sessiondecisions "github.com/lycaon/lycaon/internal/session/decisions"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/sourcefeed"
	"github.com/lycaon/lycaon/internal/watch"
	"github.com/lycaon/lycaon/internal/watchkind"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/pkg/api"
)

func wireWatchProducers(b *serveBuilder, watchStore *watch.Store) {
	if b == nil || watchStore == nil {
		return
	}
	watchStore.SetCoordinatorStateLookup(func(ctx context.Context, sessionID string) (watch.WorkerWatchStateSnapshot, error) {
		return lookupCoordinatorWatchState(b, ctx, sessionID)
	})

	unsubRepo := repochange.RegisterObserver(func(ctx context.Context, ev repochange.Event) {
		if ev.Kind == repochange.HeadMoved || ev.Kind == repochange.WorktreeChanged {
			watchStore.RecordOrHold(ctx, watch.Happening{Key: "workspace:" + ev.ProjectDir, Record: func(ctx context.Context) error {
				return watchStore.NotifyWorkspaceChange(ctx, "", ev.ProjectDir)
			}})
		}
	})
	unsubSource := sourcefeed.SubscribeAll(func(projectID, _ string, _ sourcefeed.Notice) {
		watchStore.RecordOrHold(b.startup.ctx, watch.Happening{Key: "sources:" + projectID, Record: func(ctx context.Context) error {
			return watchStore.NotifyWorkspaceChange(ctx, projectID, "")
		}})
	})
	if b.startup.resources != nil {
		b.startup.resources.Track("watch-source-observers", 90, func(context.Context) error {
			unsubRepo()
			unsubSource()
			return nil
		})
	}

	decisionChanged := func(ctx context.Context, childSessionID string) {
		watchStore.RecordOrHold(ctx, watch.Happening{Key: "decision:" + childSessionID, Record: func(ctx context.Context) error {
			return watchStore.RecordWorkerDecisions(ctx, childSessionID)
		}})
	}
	if b.sessions != nil {
		if stored, ok := b.sessions.Decisions.(*sessiondecisions.SQL); ok {
			stored.SetOnChanged(decisionChanged)
		}
	}
	if b.boards != nil && b.boards.AnswerDecision != nil {
		if resolver, ok := b.boards.AnswerDecision.Resolver.(*worker.SQLDecisionResolver); ok {
			resolver.SetOnResolved(func(ctx context.Context, answered api.WorkerDecisionRequest) {
				decisionChanged(ctx, strings.TrimSpace(answered.ChildSessionID))
			})
		}
	}
	if b.sessions != nil && b.sessions.Manager != nil {
		mgr := b.sessions.Manager
		if mgr.Coordinator.Workers != nil {
			mgr.Coordinator.Workers.OnWatchTerminal = func(ctx context.Context, parentID, jobID string) {
				watchStore.RecordOrHold(ctx, watch.Happening{Key: "workers:" + parentID, Session: parentID, Record: func(ctx context.Context) error {
					_, err := recordWorkerEvent(b, ctx, watchStore, parentID, jobID, watch.WorkerWatchEvent{Kind: watchkind.WorkerEventState, JobID: jobID})
					return err
				}})
			}
			mgr.Coordinator.Workers.OnWatchRunning = func(ctx context.Context, parentID, jobID string, kind watchkind.WorkerEvent, outcome, occID, summary string) {
				watchStore.RecordOrHold(ctx, watch.Happening{Key: occID, Session: parentID, Record: func(ctx context.Context) error {
					_, err := recordWorkerEvent(b, ctx, watchStore, parentID, "", watch.WorkerWatchEvent{
						Kind: kind, JobID: jobID, Outcome: outcome, OccurrenceID: occID, Summary: summary,
					})
					return err
				}})
			}
		}
		if mgr.Coordinator.Scans != nil {
			mgr.Coordinator.Scans.WatchSessions = watchStore.LiveScanWatchSessions
			mgr.Coordinator.Scans.OnWatchScanFinished = func(ctx context.Context, sessionID string, scan api.CodeScan) error {
				fact, ok := scanCompletionFact(scan)
				if !ok {
					return nil
				}
				_, err := watchStore.RecordScanDone(ctx, sessionID, fact)
				return err
			}
		}
	}
	if b.workerRuntime != nil && b.workerRuntime.Cancel != nil {
		b.workerRuntime.Cancel.OnJobRetired = func(ctx context.Context, childSessionID, jobID string) {
			retireJobWatches(ctx, watchStore, childSessionID, jobID)
		}
	}
}

func retireJobWatches(ctx context.Context, watchStore *watch.Store, childSessionID, jobID string) {
	if strings.TrimSpace(childSessionID) == "" || strings.TrimSpace(jobID) == "" {
		return
	}
	watchStore.RecordOrHold(ctx, watch.Happening{Key: "retired:" + jobID, Session: childSessionID, Record: func(ctx context.Context) error {
		return watchStore.RetireOwner(ctx, watch.JobOwner(childSessionID, jobID))
	}})
}

// recordWorkerEvent tells a session's watches of a worker, with the state of
// all its workers but excludingJobID. Workers whose state needs repair are
// unknown, not idle; the event itself can still be told.
func recordWorkerEvent(b *serveBuilder, ctx context.Context, watchStore *watch.Store, parentID, excludingJobID string, told watch.WorkerWatchEvent) (claimed bool, err error) {
	facts, err := coordinatorLevelFacts(b, ctx, parentID, excludingJobID)
	if err != nil && !loopwake.NeedsRepair(err) {
		return false, err
	}
	if told.WorkerHandle, err = workerName(b, ctx, told.JobID); err != nil && !loopwake.NeedsRepair(err) {
		return false, err
	}
	told.AllWorkersIdle, told.OverlayPromotePending = facts.allIdle, facts.overlayPending
	told.WholeSetUnknown, told.WholeSetInterruptReason, told.WholeSetInterruptHandles = facts.unknown, facts.interruptReason, facts.interruptHandles
	told.ParentGeneration, told.HasParentGeneration = facts.generation, facts.hasGeneration
	return watchStore.RecordWorkerEvent(ctx, parentID, told)
}

func wireProcessOutputWatchProducer(b *serveBuilder, watchStore *watch.Store) {
	if b == nil || watchStore == nil || b.sessions == nil || b.sessions.Manager == nil || b.sessions.Manager.Processes == nil || b.sessions.Manager.Processes.Background == nil {
		return
	}
	bg := b.sessions.Manager.Processes.Background
	watchStore.SetProcessOutputLookup(func(ctx context.Context, sessionID, handle string, since int64) (bgprocess.ProcessOutputState, error) {
		return bg.Output.InspectProcessOutput(ctx, sessionID, handle, since)
	})
	bg.Output.SetWatchOutputHook(b.startup.ctx, func(ctx context.Context, sessionID, handle string) {
		watchStore.RecordOrHold(ctx, watch.Happening{Key: "output:" + sessionID + ":" + handle, Session: sessionID, Record: func(ctx context.Context) error {
			return watchStore.NotifyProcessOutput(ctx, sessionID, handle)
		}})
	})
}

func bindWorkerOutcomeWatches(b *serveBuilder, bridge *worker.SessionOutcomeBridge) {
	if b == nil || bridge == nil || b.server.Coordinator == nil {
		return
	}
	watchStore := b.server.Coordinator.CoordinatorLoop().Waits.Subscriptions.WatchStore()
	if watchStore == nil {
		return
	}
	bridge.OnJobRetired = func(ctx context.Context, childSessionID, jobID string) {
		retireJobWatches(ctx, watchStore, childSessionID, jobID)
	}
	bridge.OnWorkerWatchTerminal = func(ctx context.Context, parentSessionID, jobID, status, summary string) (bool, error) {
		var outcome awaitstore.Outcome
		switch api.WorkerSummaryStatus(status) {
		case api.WorkerSummaryStatusComplete, api.WorkerSummaryStatusPartial, api.WorkerSummaryStatusCanceled, api.WorkerSummaryStatusHeld, api.WorkerSummaryStatusOpen:
			outcome = awaitstore.OutcomeSatisfied
		case api.WorkerSummaryStatusFailed:
			outcome = awaitstore.OutcomeFailed
		case api.WorkerSummaryStatusNeedsDecision:
			outcome = awaitstore.OutcomeNeedsDecision
		default:
			return false, nil
		}
		told, err := recordWorkerEvent(b, ctx, watchStore, parentSessionID, jobID, watch.WorkerWatchEvent{
			Kind: watchkind.WorkerEventTerminal, JobID: jobID, Outcome: string(outcome), Status: status, Summary: summary,
			OccurrenceID: "worker_terminal:" + strings.TrimSpace(jobID),
		})
		if loopwake.NeedsRepair(err) {
			// Asking again cannot help, so the parent hears of it without the watch.
			slog.ErrorContext(ctx, "a worker's end cannot be told to a watch", "job_id", jobID, "session_id", parentSessionID, "error", err)
			return told, nil
		}
		return told, err
	}
}

func lookupCoordinatorWatchState(b *serveBuilder, ctx context.Context, sessionID string) (watch.WorkerWatchStateSnapshot, error) {
	var snap watch.WorkerWatchStateSnapshot
	facts, err := coordinatorLevelFacts(b, ctx, sessionID, "")
	if err != nil && !loopwake.NeedsRepair(err) {
		return watch.WorkerWatchStateSnapshot{}, err
	}
	snap.AllWorkersIdle = facts.allIdle
	snap.OverlayPromotePending = facts.overlayPending
	snap.WholeSetInterruptReason = facts.interruptReason
	snap.WholeSetInterruptHandles = facts.interruptHandles
	snap.ParentGeneration = facts.generation
	snap.HasParentGeneration = facts.hasGeneration
	if facts.hasWorkers {
		snap.HasWorkerCycle = true
	}

	if b.storage.Database != nil {
		jobs, err := queryCoordinatorWorkerJobs(ctx, b, sessionID)
		if err != nil {
			return snap, err
		}
		snap.HasWorkerCycle = len(jobs) > 0
		for _, j := range jobs {
			name, err := workerName(b, ctx, j.id)
			if err != nil {
				return snap, err
			}
			if j.child != "" && b.sessions != nil && b.sessions.Decisions != nil {
				dec, ok, err := b.sessions.Decisions.Get(ctx, j.child)
				if err != nil {
					return snap, err
				}
				if ok && dec.WorkerID == j.id {
					snap.OpenDecisions = append(snap.OpenDecisions, watch.OpenWorkerDecisionFact{
						WorkerHandle: name,
						JobID:        j.id,
						Request:      dec,
					})
				}
			}
			if j.status.IsTerminal() {
				snap.SettledWorkers = append(snap.SettledWorkers, watch.SettledWorkerFact{
					WorkerHandle: name,
					JobID:        j.id,
					Status:       j.status,
				})
			}
		}
	}
	if b.scanning != nil && b.scanning.Store != nil && b.scanning.Store.Reads != nil {
		scans, err := b.scanning.Store.Reads.ListBySessionID(ctx, sessionID)
		if err != nil {
			return snap, err
		}
		for _, sc := range scans {
			if fact, ok := scanCompletionFact(sc); ok {
				snap.CompletedScans = append(snap.CompletedScans, fact)
			}
		}
	}
	return snap, nil
}

// Live delivery and registration-time reconciliation publish the same evidence.
func scanCompletionFact(scan api.CodeScan) (watch.ScanDoneFact, bool) {
	if !scan.Status.IsTerminal() {
		return watch.ScanDoneFact{}, false
	}
	var categories []string
	for _, category := range scan.Categories {
		if name := strings.TrimSpace(string(category)); name != "" {
			categories = append(categories, name)
		}
	}
	return watch.ScanDoneFact{
		ScanID:        scan.ID,
		Status:        string(scan.Status),
		Categories:    strings.Join(categories, ", "),
		FindingsCount: scan.FindingsCount,
	}, true
}

type coordinatorWorkerJobRow struct {
	id, child string
	status    api.WorkerStatus
}

func queryCoordinatorWorkerJobs(ctx context.Context, b *serveBuilder, sessionID string) ([]coordinatorWorkerJobRow, error) {
	rows, err := b.storage.Database.QueryContext(ctx,
		`SELECT id, COALESCE(child_session_id, ''), status FROM worker_jobs WHERE parent_session_id = ? ORDER BY created_at DESC LIMIT 64`,
		sessionID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var jobs []coordinatorWorkerJobRow
	for rows.Next() {
		var r coordinatorWorkerJobRow
		if err := rows.Scan(&r.id, &r.child, &r.status); err != nil {
			return nil, err
		}
		jobs = append(jobs, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return jobs, nil
}

type coordinatorWatchLevelFacts struct {
	allIdle          bool
	overlayPending   bool
	unknown          bool
	hasWorkers       bool
	interruptReason  workeroutcomes.WaitInterruptReason
	interruptHandles []string
	generation       int64
	hasGeneration    bool
}

func coordinatorLevelFacts(b *serveBuilder, ctx context.Context, sessionID, excludingJobID string) (coordinatorWatchLevelFacts, error) {
	if b.server.Coordinator == nil {
		return coordinatorWatchLevelFacts{}, nil
	}
	loop := b.server.Coordinator.CoordinatorLoop()
	overlayPending, overlayErr := loop.Waits.Subscriptions.OverlayPromoteDue(ctx, sessionID)
	proj, hasGen, err := loop.Cycles.WholeSetWait(ctx, sessionID, excludingJobID)
	if err == nil && overlayErr != nil {
		return coordinatorWatchLevelFacts{}, overlayErr
	}
	if err != nil || !proj.Known {
		return coordinatorWatchLevelFacts{
			overlayPending:  overlayPending,
			unknown:         true,
			interruptReason: workeroutcomes.WaitInterruptUnknown,
		}, err
	}
	var handles []string
	switch proj.InterruptReason {
	case workeroutcomes.WaitInterruptDecision:
		handles = watchHandlesFromWorkerKeys(proj.AskingWorkers)
	case workeroutcomes.WaitInterruptPrerequisiteAction:
		handles = watchHandlesFromWorkerKeys(proj.ActionableDependents)
	case workeroutcomes.WaitInterruptNone, workeroutcomes.WaitInterruptUnknown:
		// No interrupt handles to attach.
	}
	hasWorkers := len(proj.OutstandingWorkers) > 0 || len(proj.OutstandingDeliveryJobs) > 0 || len(proj.AskingWorkers) > 0 || len(proj.ActionableDependents) > 0
	return coordinatorWatchLevelFacts{
		allIdle:          proj.Satisfied,
		overlayPending:   overlayPending,
		hasWorkers:       hasWorkers,
		interruptReason:  proj.InterruptReason,
		interruptHandles: handles,
		generation:       proj.Generation,
		hasGeneration:    hasGen,
	}, nil
}

func watchHandlesFromWorkerKeys(keys []workeroutcomes.WorkerRoundKey) []string {
	if len(keys) == 0 {
		return nil
	}
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		h := strings.TrimSpace(k.WorkerName)
		if h == "" {
			h = strings.TrimSpace(k.JobID)
		}
		if h == "" {
			h = strings.TrimSpace(k.WorkerID)
		}
		if h != "" {
			out = append(out, h)
		}
	}
	return out
}

// workerName is the name of the worker whose round a job is, "" without one.
func workerName(b *serveBuilder, ctx context.Context, jobID string) (string, error) {
	if b.boards == nil || b.boards.WorkerRecords == nil {
		return "", nil
	}
	names, _, err := b.boards.WorkerRecords.NamesByJob(ctx, jobID)
	return strings.TrimSpace(names.Worker), err
}
