package app

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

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
			_ = watchStore.NotifyWorkspaceChange(ctx, "", ev.ProjectDir)
		}
	})
	unsubSource := sourcefeed.SubscribeAll(func(projectID, _ string, _ sourcefeed.Notice) {
		_ = watchStore.NotifyWorkspaceChange(b.startup.ctx, projectID, "")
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
						_, _ = watchStore.RecordWorkerDecisionOpened(ctx, parentID, workerName, dec.WorkerID, dec)
					}
				},
				func(ctx context.Context, childSessionID string) {
					parentID, workerName, jobID := resolveChildWorkerIdentity(b, ctx, childSessionID)
					if parentID != "" {
						_ = watchStore.RecordWorkerDecisionClosed(ctx, parentID, workerName, jobID, "closed")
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
					_ = watchStore.RecordWorkerDecisionClosed(ctx, parentID, workerName, dec.WorkerID, "closed")
				}
			})
		}
	}
	if b.sessions != nil && b.sessions.Manager != nil {
		mgr := b.sessions.Manager
		if mgr.Coordinator.Workers != nil {
			mgr.Coordinator.Workers.OnWatchTerminal = func(ctx context.Context, parentID, jobID string) {
				facts, _ := coordinatorLevelFacts(b, ctx, parentID, jobID)
				_, _ = watchStore.RecordWorkerEvent(ctx, parentID, watch.WorkerWatchEvent{
					Kind:                     watchkind.WorkerEventState,
					JobID:                    jobID,
					AllWorkersIdle:           facts.allIdle,
					OverlayPromotePending:    facts.overlayPending,
					WholeSetUnknown:          facts.unknown,
					WholeSetInterruptReason:  facts.interruptReason,
					WholeSetInterruptHandles: facts.interruptHandles,
					ParentGeneration:         facts.generation,
					HasParentGeneration:      facts.hasGeneration,
				})
			}
			mgr.Coordinator.Workers.OnWatchRunning = func(ctx context.Context, parentID, jobID, workerName string, kind watchkind.WorkerEvent, outcome, occID, summary string) {
				facts, _ := coordinatorLevelFacts(b, ctx, parentID, "")
				_, _ = watchStore.RecordWorkerEvent(ctx, parentID, watch.WorkerWatchEvent{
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
				claimed, _ := watchStore.RecordScanDone(ctx, sessionID, fact)
				return claimed
			}
		}
	}
	if b.workerRuntime != nil && b.workerRuntime.Cancel != nil {
		b.workerRuntime.Cancel.OnJobSettled = func(ctx context.Context, childSessionID, jobID string) error {
			return settleJobWatches(ctx, b, watchStore, childSessionID, jobID)
		}
	}
	if b.boards != nil && b.boards.WorkerMessages != nil {
		b.boards.WorkerMessages.CarriedSubscriptions = func(ctx context.Context, childSessionID, jobID string) ([]string, error) {
			return watchStore.LiveSubscriptionHandles(ctx, watch.JobOwner(childSessionID, jobID))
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
		_ = watchStore.NotifyProcessOutput(ctx, sessionID, handle)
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
	bridge.OnJobSettled = func(ctx context.Context, childSessionID, jobID string) error {
		return settleJobWatches(ctx, b, watchStore, childSessionID, jobID)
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
		facts, _ := coordinatorLevelFacts(b, ctx, parentSessionID, jobID)
		claimed, _ := watchStore.RecordWorkerEvent(ctx, parentSessionID, watch.WorkerWatchEvent{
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
		})
		return claimed
	}
}

// settleJobWatches passes a settled worker job's subscriptions to the round that
// follows it, and retires them when none does.
func settleJobWatches(ctx context.Context, b *serveBuilder, watchStore *watch.Store, childSessionID, jobID string) error {
	if strings.TrimSpace(childSessionID) == "" || strings.TrimSpace(jobID) == "" {
		return nil
	}
	next, err := followingRoundJobID(ctx, b, jobID)
	if err != nil {
		return fmt.Errorf("read the round after %s: %w", jobID, err)
	}
	_, err = watchStore.TransferJobWatches(ctx, childSessionID, jobID, next)
	return err
}

// followingRoundJobID returns the unsettled round a settled job led to. A round
// stopped before this job's outcome was delivered is passed over for the one
// admitted after it.
func followingRoundJobID(ctx context.Context, b *serveBuilder, jobID string) (string, error) {
	if b == nil || b.storage.Database == nil {
		return "", nil
	}
	var next string
	err := b.storage.Database.QueryRowContext(ctx, `WITH RECURSIVE following(worker_id, next_round) AS (
			SELECT worker_id, next_round FROM worker_rounds WHERE job_id = ?
			UNION ALL
			SELECT r.worker_id, r.next_round
			FROM following f
			JOIN worker_rounds r ON r.worker_id = f.worker_id AND r.ordinal = f.next_round
			JOIN worker_jobs j ON j.id = r.job_id
			WHERE j.status IN ('complete', 'failed', 'canceled')
		)
		SELECT r.job_id
		FROM following f
		JOIN worker_rounds r ON r.worker_id = f.worker_id AND r.ordinal = f.next_round
		JOIN worker_jobs j ON j.id = r.job_id
		WHERE j.status NOT IN ('complete', 'failed', 'canceled')`, strings.TrimSpace(jobID)).Scan(&next)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return next, err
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
		rows, err := workeroutcomes.QuerySessionWorkerRoundRows(ctx, b.storage.Database, sessionID)
		if err != nil {
			return snap, err
		}
		snap.HasWorkerCycle = len(rows) > 0
		rounds := make([]workeroutcomes.WorkerRoundFact, 0, len(rows))
		for _, row := range rows {
			fact := row.Fact
			if fact.WorkerHandle == "" {
				_, fact.WorkerHandle = resolveWorkerParentAndName(b, ctx, fact.JobID, row.ChildSessionID)
			}
			if row.ChildSessionID != "" && b.sessions != nil && b.sessions.Decisions != nil {
				dec, ok, err := b.sessions.Decisions.Get(ctx, row.ChildSessionID)
				if err != nil {
					return snap, err
				}
				if ok && dec.WorkerID == fact.JobID {
					snap.OpenDecisions = append(snap.OpenDecisions, watch.OpenWorkerDecisionFact{
						WorkerHandle: fact.WorkerHandle,
						JobID:        fact.JobID,
						Request:      dec,
					})
				}
			}
			rounds = append(rounds, fact)
		}
		for _, settled := range workeroutcomes.LatestSettledWorkerRounds(rounds) {
			snap.SettledWorkers = append(snap.SettledWorkers, watch.SettledWorkerFact{
				WorkerHandle: settled.WorkerHandle,
				JobID:        settled.JobID,
				Status:       settled.Status,
				Summary:      settled.Summary,
			})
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
	if b.workerRuntime != nil && b.workerRuntime.Queue != nil && strings.TrimSpace(jobID) != "" {
		if task, ok := b.workerRuntime.Queue.Lookup(ctx, jobID); ok && task != nil {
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
