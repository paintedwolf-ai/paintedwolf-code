package app

import (
	"context"
	"log/slog"
	"strings"
	"sync/atomic"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/bgprocess"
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
			dir := ev.ProjectDir
			watchStore.DeliverOrRetry(ctx, "workspace_change::"+dir, func(retryCtx context.Context) error {
				return watchStore.NotifyWorkspaceChange(retryCtx, "", dir)
			})
		}
	})
	unsubSource := sourcefeed.SubscribeAll(func(projectID, _ string, _ sourcefeed.Notice) {
		pid := projectID
		watchStore.DeliverOrRetry(b.startup.ctx, "workspace_change:"+pid+":", func(retryCtx context.Context) error {
			return watchStore.NotifyWorkspaceChange(retryCtx, pid, "")
		})
	})
	if b.startup.resources != nil {
		b.startup.resources.Track("watch-source-observers", 90, func(context.Context) error {
			unsubRepo()
			unsubSource()
			return nil
		})
	}

	if b.sessions != nil && b.sessions.Decisions != nil {
		if sqlDec, ok := b.sessions.Decisions.(*sessiondecisions.SQL); ok && sqlDec != nil {
			sqlDec.SetWatchHooks(
				func(ctx context.Context, dec api.WorkerDecisionRequest) {
					parentID, workerName := resolveWorkerParentAndName(b, ctx, dec.WorkerID, dec.ChildSessionID)
					if parentID != "" {
						watchStore.DeliverOrRetry(ctx, "worker_decision_opened:"+parentID+":"+dec.WorkerID, func(retryCtx context.Context) error {
							_, err := watchStore.RecordWorkerDecisionOpened(retryCtx, parentID, workerName, dec.WorkerID, dec)
							return err
						})
					}
				},
				func(ctx context.Context, childSessionID string) {
					parentID, workerName, jobID := resolveChildWorkerIdentity(b, ctx, childSessionID)
					if parentID != "" {
						watchStore.DeliverOrRetry(ctx, "worker_decision_closed:"+parentID+":"+workerName+":"+jobID, func(retryCtx context.Context) error {
							return watchStore.RecordWorkerDecisionClosed(retryCtx, parentID, workerName, jobID, "closed")
						})
					}
				},
			)
		}
	}
	if b.boards != nil && b.boards.AnswerDecision != nil {
		if sqlRes, ok := b.boards.AnswerDecision.Resolver.(*worker.SQLDecisionResolver); ok && sqlRes != nil {
			sqlRes.SetOnResolved(func(ctx context.Context, dec api.WorkerDecisionRequest) {
				parentID, workerName := resolveWorkerParentAndName(b, ctx, dec.WorkerID, dec.ChildSessionID)
				if parentID != "" {
					watchStore.DeliverOrRetry(ctx, "worker_decision_closed:"+parentID+":"+workerName+":"+dec.WorkerID, func(retryCtx context.Context) error {
						return watchStore.RecordWorkerDecisionClosed(retryCtx, parentID, workerName, dec.WorkerID, "closed")
					})
				}
			})
		}
	}
	if b.sessions != nil && b.sessions.Manager != nil {
		mgr := b.sessions.Manager
		if mgr.Coordinator.Workers != nil {
			mgr.Coordinator.Workers.OnWatchTerminal = func(ctx context.Context, parentID, jobID string) {
				facts := readCoordinatorLevelFacts(b, ctx, parentID, jobID)
				ev := watch.WorkerWatchEvent{
					Kind:                     watchkind.WorkerEventState,
					JobID:                    jobID,
					AllWorkersIdle:           facts.allIdle,
					OverlayPromotePending:    facts.overlayPending,
					WholeSetUnknown:          facts.unknown,
					WholeSetInterruptReason:  facts.interruptReason,
					WholeSetInterruptHandles: facts.interruptHandles,
					ParentGeneration:         facts.generation,
					HasParentGeneration:      facts.hasGeneration,
				}
				watchStore.DeliverOrRetry(ctx, "worker_state:"+parentID+":"+jobID, func(retryCtx context.Context) error {
					_, err := watchStore.RecordWorkerEvent(retryCtx, parentID, ev)
					return err
				})
			}
			mgr.Coordinator.Workers.OnWatchRunning = func(ctx context.Context, parentID, jobID, workerName string, kind watchkind.WorkerEvent, outcome, occID, summary string) {
				facts := readCoordinatorLevelFacts(b, ctx, parentID, "")
				ev := watch.WorkerWatchEvent{
					Kind:                     kind,
					WorkerHandle:             workerName,
					JobID:                    jobID,
					Outcome:                  outcome,
					OccurrenceID:             occID,
					Summary:                  summary,
					AllWorkersIdle:           facts.allIdle,
					OverlayPromotePending:    facts.overlayPending,
					WholeSetUnknown:          facts.unknown,
					WholeSetInterruptReason:  facts.interruptReason,
					WholeSetInterruptHandles: facts.interruptHandles,
					ParentGeneration:         facts.generation,
					HasParentGeneration:      facts.hasGeneration,
				}
				watchStore.DeliverOrRetry(ctx, "worker_event:"+parentID+":"+string(kind)+":"+occID+":"+jobID, func(retryCtx context.Context) error {
					_, err := watchStore.RecordWorkerEvent(retryCtx, parentID, ev)
					return err
				})
			}
		}
		if mgr.Coordinator.Scans != nil {
			mgr.Coordinator.Scans.WatchSessions = watchStore.LiveScanWatchSessions
			mgr.Coordinator.Scans.OnWatchScanFinished = func(ctx context.Context, sessionID string, scan api.CodeScan) bool {
				fact, ok := scanCompletionFact(scan)
				if !ok {
					return false
				}
				var claimed atomic.Bool
				watchStore.DeliverOrRetry(ctx, "scan_done:"+sessionID+":"+fact.ScanID, func(retryCtx context.Context) error {
					recorded, err := watchStore.RecordScanDone(retryCtx, sessionID, fact)
					if err != nil {
						return err
					}
					claimed.Store(recorded)
					return nil
				})
				return claimed.Load()
			}
		}
	}
	if b.workerRuntime != nil && b.workerRuntime.Cancel != nil {
		b.workerRuntime.Cancel.OnJobRetired = func(ctx context.Context, childSessionID, jobID string) {
			if strings.TrimSpace(childSessionID) != "" && strings.TrimSpace(jobID) != "" {
				owner := watch.JobOwner(childSessionID, jobID)
				watchStore.DeliverOrRetry(ctx, "retire_owner:"+owner.SessionID+":"+owner.WorkerJobID, func(retryCtx context.Context) error {
					return watchStore.RetireOwner(retryCtx, owner)
				})
			}
		}
	}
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
		watchStore.DeliverOrRetry(ctx, "process_output:"+sessionID+":"+handle, func(retryCtx context.Context) error {
			return watchStore.NotifyProcessOutput(retryCtx, sessionID, handle)
		})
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
		if strings.TrimSpace(childSessionID) != "" && strings.TrimSpace(jobID) != "" {
			owner := watch.JobOwner(childSessionID, jobID)
			watchStore.DeliverOrRetry(ctx, "retire_owner:"+owner.SessionID+":"+owner.WorkerJobID, func(retryCtx context.Context) error {
				return watchStore.RetireOwner(retryCtx, owner)
			})
		}
	}
	bridge.OnWorkerWatchTerminal = func(ctx context.Context, parentSessionID, jobID, status, summary string) bool {
		_, workerName := resolveWorkerParentAndName(b, ctx, jobID, "")
		var outcome awaitstore.Outcome
		switch api.WorkerSummaryStatus(status) {
		case api.WorkerSummaryStatusComplete, api.WorkerSummaryStatusPartial, api.WorkerSummaryStatusCanceled, api.WorkerSummaryStatusHeld, api.WorkerSummaryStatusOpen:
			outcome = awaitstore.OutcomeSatisfied
		case api.WorkerSummaryStatusFailed:
			outcome = awaitstore.OutcomeFailed
		case api.WorkerSummaryStatusNeedsDecision:
			outcome = awaitstore.OutcomeNeedsDecision
		default:
			return false
		}
		facts := readCoordinatorLevelFacts(b, ctx, parentSessionID, jobID)
		ev := watch.WorkerWatchEvent{
			Kind:                     watchkind.WorkerEventTerminal,
			WorkerHandle:             workerName,
			JobID:                    jobID,
			Outcome:                  string(outcome),
			Status:                   status,
			Summary:                  summary,
			OccurrenceID:             "worker_terminal:" + strings.TrimSpace(jobID),
			AllWorkersIdle:           facts.allIdle,
			OverlayPromotePending:    facts.overlayPending,
			WholeSetUnknown:          facts.unknown,
			WholeSetInterruptReason:  facts.interruptReason,
			WholeSetInterruptHandles: facts.interruptHandles,
			ParentGeneration:         facts.generation,
			HasParentGeneration:      facts.hasGeneration,
		}
		var claimed atomic.Bool
		watchStore.DeliverOrRetry(ctx, "worker_terminal:"+parentSessionID+":"+strings.TrimSpace(jobID), func(retryCtx context.Context) error {
			recorded, err := watchStore.RecordWorkerEvent(retryCtx, parentSessionID, ev)
			if err != nil {
				return err
			}
			claimed.Store(recorded)
			return nil
		})
		return claimed.Load()
	}
}

func lookupCoordinatorWatchState(b *serveBuilder, ctx context.Context, sessionID string) (watch.WorkerWatchStateSnapshot, error) {
	var snap watch.WorkerWatchStateSnapshot
	facts, err := coordinatorLevelFacts(b, ctx, sessionID, "")
	// An unknown worker set cannot certify idle, but scan and job facts remain observable.
	if err != nil {
		if unknown, ok := workeroutcomes.IsReadUnknown(err); !ok || unknown.Kind != workeroutcomes.ReadUnknownRecoveryRequired {
			return watch.WorkerWatchStateSnapshot{}, err
		}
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
			_, workerName := resolveWorkerParentAndName(b, ctx, j.id, j.child)
			if j.child != "" && b.sessions != nil && b.sessions.Decisions != nil {
				dec, ok, err := b.sessions.Decisions.Get(ctx, j.child)
				if err != nil {
					return snap, err
				}
				if ok && dec.WorkerID == j.id {
					snap.OpenDecisions = append(snap.OpenDecisions, watch.OpenWorkerDecisionFact{
						WorkerHandle: workerName,
						JobID:        j.id,
						Request:      dec,
					})
				}
			}
			if j.status.IsTerminal() {
				snap.SettledWorkers = append(snap.SettledWorkers, watch.SettledWorkerFact{
					WorkerHandle: workerName,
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

func readCoordinatorLevelFacts(b *serveBuilder, ctx context.Context, sessionID, excludingJobID string) coordinatorWatchLevelFacts {
	facts, err := coordinatorLevelFacts(b, ctx, sessionID, excludingJobID)
	if err != nil {
		slog.WarnContext(ctx, "coordinator level facts read failed", "session_id", sessionID, "error", err)
		facts.allIdle = false
		facts.unknown = true
		facts.interruptReason = workeroutcomes.WaitInterruptUnknown
	}
	return facts
}

func coordinatorLevelFacts(b *serveBuilder, ctx context.Context, sessionID, excludingJobID string) (coordinatorWatchLevelFacts, error) {
	if b.server.Coordinator == nil {
		return coordinatorWatchLevelFacts{}, nil
	}
	loop := b.server.Coordinator.CoordinatorLoop()
	overlayPending := loop.Waits.Subscriptions.OverlayPromoteDue(ctx, sessionID)
	proj, hasGen, err := loop.Cycles.WholeSetWait(ctx, sessionID, excludingJobID)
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

func resolveWorkerParentAndName(b *serveBuilder, ctx context.Context, jobID, childSessionID string) (string, string) {
	var parentID, workerName string
	if b.workerRuntime != nil && b.workerRuntime.Tasks != nil && strings.TrimSpace(jobID) != "" {
		if task, ok := b.workerRuntime.Tasks.Lookup(ctx, jobID); ok && task != nil {
			parentID = strings.TrimSpace(task.ParentSessionID)
		}
	}
	if parentID == "" && strings.TrimSpace(childSessionID) != "" && b.storage.Sessions != nil && b.storage.Sessions.Sessions != nil {
		if sess, err := b.storage.Sessions.Sessions.Get(ctx, childSessionID); err == nil && sess != nil {
			parentID = strings.TrimSpace(sess.ParentSessionID)
		}
	}
	if b.boards != nil && b.boards.WorkerRecords != nil && strings.TrimSpace(jobID) != "" {
		if names, ok, err := b.boards.WorkerRecords.NamesByJob(ctx, jobID); err == nil && ok {
			workerName = strings.TrimSpace(names.Worker)
		}
	}
	return parentID, workerName
}

func resolveChildWorkerIdentity(b *serveBuilder, ctx context.Context, childSessionID string) (string, string, string) {
	var jobID string
	if b.storage.Database != nil && strings.TrimSpace(childSessionID) != "" {
		_ = b.storage.Database.QueryRowContext(ctx,
			`SELECT id FROM worker_jobs WHERE child_session_id = ? ORDER BY created_at DESC LIMIT 1`,
			strings.TrimSpace(childSessionID)).Scan(&jobID)
	}
	parentID, workerName := resolveWorkerParentAndName(b, ctx, jobID, childSessionID)
	return parentID, workerName, jobID
}
