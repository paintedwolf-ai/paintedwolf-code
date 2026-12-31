package app

import (
	"context"
	"database/sql"

	"github.com/google/uuid"

	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/actionoutcome"
	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/cost"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/people"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/session/lifecycle"
	"github.com/lycaon/lycaon/internal/session/promptinput"
	"github.com/lycaon/lycaon/internal/session/spendguard"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/turnkind"
	"github.com/lycaon/lycaon/internal/watch"
	"github.com/lycaon/lycaon/pkg/api"
)

type standingDispatchTracker struct {
	lifetime context.Context
	mu       sync.Mutex
	active   map[string]int
}

// A checkpoint can outlive the request that started the run. Host shutdown
// still has to release any resume waiting on a project slot.
func (t *standingDispatchTracker) onShutdown(cancel context.CancelFunc) func() bool {
	if t == nil || t.lifetime == nil {
		return func() bool { return false }
	}
	return context.AfterFunc(t.lifetime, cancel)
}

func (t *standingDispatchTracker) enter(sessionID string) {
	if t == nil || strings.TrimSpace(sessionID) == "" {
		return
	}
	sid := strings.TrimSpace(sessionID)
	t.mu.Lock()
	if t.active == nil {
		t.active = make(map[string]int)
	}
	t.active[sid]++
	t.mu.Unlock()
}

func (t *standingDispatchTracker) leave(sessionID string) {
	if t == nil || strings.TrimSpace(sessionID) == "" {
		return
	}
	sid := strings.TrimSpace(sessionID)
	t.mu.Lock()
	if n := t.active[sid]; n <= 1 {
		delete(t.active, sid)
	} else {
		t.active[sid] = n - 1
	}
	t.mu.Unlock()
}

func (t *standingDispatchTracker) isActive(sessionID string) bool {
	if t == nil || strings.TrimSpace(sessionID) == "" {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.active[strings.TrimSpace(sessionID)] > 0
}

func (b *serveBuilder) watchStore() *watch.Store {
	if b == nil || b.server.Coordinator == nil {
		return nil
	}
	return b.server.Coordinator.CoordinatorLoop().Waits.Subscriptions.WatchStore()
}

func (b *serveBuilder) deliverOrRetry(ctx context.Context, key string, fn func(context.Context) error) {
	if ws := b.watchStore(); ws != nil {
		ws.RecordOrHold(ctx, watch.Happening{Key: key, Record: fn})
		return
	}
	if err := fn(ctx); err != nil {
		slog.WarnContext(ctx, "no watch store can hold the failed step", "key", key, "error", err)
	}
}

func wireStandingWatchHost(b *serveBuilder, watchStore *watch.Store) {
	if b == nil || watchStore == nil || watchStore.Standing() == nil {
		return
	}
	engine := watchStore.Standing()
	if b.sessions != nil && b.sessions.Manager != nil {
		mgr := b.sessions.Manager
		if mgr.Runner != nil && mgr.Runner.Spend != nil {
			mgr.Runner.Spend.SetRunSpendLookup(engine.ActiveRunSpend)
		}
		if mgr.Chats != nil {
			mgr.Chats.SetOnSessionUnavailable(func(ctx context.Context, sessionID string) {
				watchStore.RecordOrHold(ctx, watch.Happening{Key: "standing_session_closed:" + sessionID, Record: func(ctx context.Context) error {
					return engine.NotifySessionClosedOrDeleted(ctx, sessionID)
				}})
			})
		}
	}

	var wg sync.WaitGroup
	tracker := &standingDispatchTracker{lifetime: b.startup.ctx}
	engine.SetCallbacks(watch.StandingCallbacks{
		ResolveExecution: func(ctx context.Context, sw watch.StandingWatch) (string, error) {
			return resolveWatchExecution(ctx, b, sw)
		},
		ModelPriceCheck: func(ctx context.Context, projectID, modelID string) (bool, error) {
			return standingModelPriceCheck(b, ctx, projectID, modelID)
		},
		SessionTargetCheck: func(ctx context.Context, projectID, sessionID string) (bool, bool, error) {
			return standingSessionTargetCheck(b, ctx, projectID, sessionID)
		},
		ProjectDefaults: func(_ context.Context, roots []string) (string, string, string) {
			return standingProjectDefaults(b, roots)
		},
		RunDispatcher: func(ctx context.Context, sw watch.StandingWatch, run watch.WatchRun, promptText string) (watch.StandingRunDispatchOutcome, error) {
			return dispatchStandingWatchRun(b, ctx, &wg, engine, tracker, sw, run, promptText)
		},
	})
	if b.events != nil {
		watchStore.SetEventOutbox(b.events.Outbox)
	}

	var stopCh chan struct{}
	var unsub func()
	if b.events != nil && b.events.Hub != nil {
		ch, u, err := b.events.Hub.Subscribe(b.startup.ctx, events.Subscription{
			Viewer: people.Person{ID: "standing-watch-host", Role: api.PersonRoleOwner},
		})
		if err == nil {
			stopCh = make(chan struct{})
			unsub = u
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					select {
					case <-stopCh:
						return
					case env, ok := <-ch:
						if !ok {
							return
						}
						observeStandingWatchEvent(b.startup.ctx, b, engine, tracker, env)
					}
				}
			}()
		}
	}
	if b.startup.resources != nil {
		lifetime, stopHost := context.WithCancel(b.startup.ctx)
		tracker.lifetime = lifetime
		b.startup.resources.Track("standing-watch-events", 89, func(context.Context) error {
			stopHost()
			if stopCh != nil {
				close(stopCh)
			}
			if unsub != nil {
				unsub()
			}
			wg.Wait()
			return nil
		})
	}
}

func observeStandingWatchEvent(ctx context.Context, b *serveBuilder, engine *watch.StandingEngine, tracker *standingDispatchTracker, env api.EventEnvelope) {
	if env.Topic == api.EventTopicCheckpoint {
		var ev api.CheckpointEvent
		if json.Unmarshal(env.Data, &ev) != nil || strings.TrimSpace(ev.SessionID) == "" {
			return
		}
		if tracker.isActive(ev.SessionID) {
			return
		}
		if err := engine.ReconcileSession(ctx, ev.SessionID); err != nil {
			slog.WarnContext(ctx, "checkpoint reconciliation deferred", "error", err)
		}
		return
	}
	if env.Topic == api.EventTopicSession {
		var ev api.SessionEvent
		if json.Unmarshal(env.Data, &ev) != nil || strings.TrimSpace(ev.ID) == "" {
			return
		}
		if ev.Action == api.SessionEventActionDeleted {
			engine.Store().RecordOrHold(ctx, watch.Happening{Key: "standing_session_closed:" + ev.ID, Record: func(ctx context.Context) error {
				return engine.NotifySessionClosedOrDeleted(ctx, ev.ID)
			}})
			return
		}
		if ev.Action == api.SessionEventActionCreated {
			return
		}
		if ev.Status == api.SessionStatusIdle {
			b.watchStore().OfferAmbientWake(ev.ID)
		}
		if ev.Status == api.SessionStatusIdle && !tracker.isActive(ev.ID) {
			if err := engine.ReconcileSession(ctx, ev.ID); err != nil {
				slog.WarnContext(ctx, "watch reconciliation deferred", "error", err)
			}
		}
	}
}

func standingModelPriceCheck(b *serveBuilder, ctx context.Context, _, modelID string) (bool, error) {
	modelID = strings.TrimSpace(modelID)
	if modelID == "" || b.providers.Costs == nil {
		return false, nil
	}
	providerID, model := splitProviderModelID(modelID)
	if est, estErr := b.providers.Costs.Estimate(ctx, providerID, model, cost.TokenUsage{PromptTokens: 1000, CompletionTokens: 1000}); estErr == nil {
		return !est.Unpriced, nil
	}
	return false, nil
}

func splitProviderModelID(modelID string) (string, string) {
	if p, m, ok := strings.Cut(strings.TrimSpace(modelID), ":"); ok && p != "" && m != "" {
		return p, m
	}
	return "", strings.TrimSpace(modelID)
}

func standingSessionTargetCheck(b *serveBuilder, ctx context.Context, projectID, sessionID string) (bool, bool, error) {
	if b.storage.Sessions == nil || b.storage.Sessions.Sessions == nil {
		return false, false, nil
	}
	sess, getErr := b.storage.Sessions.Sessions.Get(ctx, strings.TrimSpace(sessionID))
	if getErr != nil && !errors.Is(getErr, sessionstore.ErrSessionNotFound) {
		return false, false, getErr
	}
	if getErr == nil && sess != nil && sess.ProjectID == strings.TrimSpace(projectID) && sess.ArchivedAt == nil && !sess.IsWorkerChild() {
		if b.sessions != nil && b.sessions.Manager != nil && b.sessions.Manager.Submissions != nil {
			eligible, retryable := b.sessions.Manager.Submissions.AmbientWakeEligible(ctx, sess.ID)
			return eligible || retryable, !eligible && retryable, nil
		}
		return true, sess.Status != api.SessionStatusIdle, nil
	}
	return false, false, nil
}

func standingProjectDefaults(b *serveBuilder, roots []string) (string, string, string) {
	tz := time.Local.String()
	if tz == "" || strings.EqualFold(tz, "Local") {
		tz = "UTC"
	}

	modelID := ""
	if b.providers.Service != nil && b.providers.Service.Policy != nil {
		if policy, err := b.providers.Service.Policy.GetForProjectRoots(roots); err == nil {
			if policy.Coordinator.ProviderID != "" && policy.Coordinator.Model != "" {
				modelID = policy.Coordinator.ProviderID + ":" + policy.Coordinator.Model
			} else if policy.Coordinator.Model != "" {
				modelID = policy.Coordinator.Model
			}
		}
	}
	return api.DefaultWorkflowID, modelID, tz
}

func retryStandingDispatch(ctx context.Context, engine *watch.StandingEngine, projectID string) {
	engine.Store().RecordOrHold(ctx, watch.Happening{Key: "standing_dispatch:" + projectID, Record: func(ctx context.Context) error {
		return engine.DispatchProjectRuns(ctx, projectID)
	}})
}

func retryStandingTargetUnavailable(ctx context.Context, engine *watch.StandingEngine, sw watch.StandingWatch) {
	engine.Store().RecordOrHold(ctx, watch.Happening{Key: "standing_target_unavailable:" + sw.ProjectID + ":" + sw.WatchID, Record: func(ctx context.Context) error {
		return engine.TargetUnavailable(ctx, sw)
	}})
}

func dispatchStandingWatchRun(
	b *serveBuilder,
	ctx context.Context,
	wg *sync.WaitGroup,
	engine *watch.StandingEngine,
	tracker *standingDispatchTracker,
	sw watch.StandingWatch,
	run watch.WatchRun,
	promptText string,
) (watch.StandingRunDispatchOutcome, error) {
	if b.sessions == nil || b.sessions.Manager == nil || b.sessions.Manager.Submissions == nil || b.storage.Sessions == nil {
		return watch.StandingRunDispatchOutcome{}, errors.New("standing watch host unavailable")
	}
	providerID, model := splitProviderModelID(sw.ModelID)
	sessionID := strings.TrimSpace(run.SessionID)
	ownerCtx := people.WithCaller(ctx, people.Person{ID: sw.OwnerPersonID, Role: api.PersonRoleOwner})
	if sw.Target.Kind == api.StandingWatchTargetKindNewChat {
		if sessionID == "" {
			sessionID = uuid.NewString()
			_, err := b.storage.Sessions.Sessions.CreateReserved(ownerCtx, sessionID, api.CreateSessionRequest{
				ProjectID: sw.ProjectID, Posture: api.SessionPostureBuild, ProviderID: providerID, Model: model,
			}, sw.ProjectID, api.SessionStatusIdle, func(txCtx context.Context, tx *sql.Tx) error {
				return engine.LinkRunSessionTx(txCtx, tx, run.RunID, sessionID)
			})
			if err != nil {
				return watch.StandingRunDispatchOutcome{}, err
			}
			watch.NotifyEvents(b.watchStore())
		}
	} else {
		sessionID = strings.TrimSpace(sw.Target.SessionID)
		eligible, retryable := b.sessions.Manager.Submissions.AmbientWakeEligible(ctx, sessionID)
		if !eligible {
			if retryable {
				return watch.StandingRunDispatchOutcome{SessionID: sessionID, BusyRetry: true}, nil
			}
			return watch.StandingRunDispatchOutcome{SessionID: sessionID}, engine.TargetUnavailable(ctx, sw)
		}
	}
	if b.workflows != nil && b.workflows.Manager != nil && b.workflows.Manager.Ambient != nil {
		if wfErr := attachWatchWorkflow(ownerCtx, b.workflows.Manager.Ambient, sessionID, sw); wfErr != nil {
			return watch.StandingRunDispatchOutcome{SessionID: sessionID}, wfErr
		}
	}

	in := promptinput.Input{
		TurnKind:       turnkind.HostSignal,
		SubmissionID:   run.RunID,
		AuthorPersonID: sw.OwnerPersonID,
		Text:           promptText,
		ProseFinish:    true,
		HostSignal: &promptinput.HostSignal{
			Kind:              api.MessageKindStandingWatchPrompt,
			ID:                "standing_watch_run:" + run.RunID,
			TranscriptVisible: true,
			AuthorPersonID:    sw.OwnerPersonID,
		},
	}
	runCtx := people.WithoutCaller(context.WithoutCancel(ctx))
	runCtx, releaseOutcome := actionoutcome.Producer(runCtx)
	if !sw.AllowUnpriced {
		runCtx = cost.WithRequiredLedger(runCtx, run.RunID)
	}
	runCtx = hitl.WithCheckpointExecution(runCtx, func(waitCtx context.Context, checkpointID string) (func(context.Context) error, error) {
		if err := engine.MarkWaitingForOwnerByID(waitCtx, run.RunID, sessionID, checkpointID); err != nil {
			return nil, err
		}
		return func(resumeCtx context.Context) error {
			resumeCtx, cancel := context.WithCancel(resumeCtx)
			defer cancel()
			detach := tracker.onShutdown(cancel)
			defer detach()
			return engine.AwaitResume(resumeCtx, sw.ProjectID, run.RunID, sessionID)
		}, nil
	})
	existingChat := sw.Target.Kind == api.StandingWatchTargetKindExistingChat
	tracker.enter(sessionID)
	wg.Add(1)
	go func(runID, sid string) {
		defer wg.Done()
		finish := func(status watch.WatchRunStatus) error {
			err := engine.FinishDispatch(runCtx, runID, sid, status)
			if err != nil {
				slog.WarnContext(runCtx, "watch outcome deferred", "run_id", runID, "error", err)
			}
			return err
		}
		defer releaseOutcome()
		leftTracker := false
		leaveTracker := func() {
			if !leftTracker {
				leftTracker = true
				tracker.leave(sid)
			}
		}
		defer leaveTracker()
		turnCtx := runCtx
		if existingChat {
			var unlockDispatch func()
			turnCtx, unlockDispatch = b.sessions.Manager.Submissions.LockDispatch(runCtx, sid)
			eligible, retryable := b.sessions.Manager.Submissions.AmbientWakeEligible(turnCtx, sid)
			if !eligible {
				if retryable {
					requeueErr := finish(watch.RunPending)
					unlockDispatch()
					leaveTracker()
					if requeueErr == nil {
						if eligibleNow, _ := b.sessions.Manager.Submissions.AmbientWakeEligible(runCtx, sid); eligibleNow {
							retryStandingDispatch(runCtx, engine, sw.ProjectID)
						}
					}
					return
				}
				unlockDispatch()
				slog.WarnContext(runCtx, "standing watch existing_chat target ineligible at admission", "run_id", runID, "session_id", sid)
				retryStandingTargetUnavailable(runCtx, engine, sw)
				return
			}
			defer unlockDispatch()
		}
		admitted := false
		var resp *promptresult.Result
		dispatch := func(ctx context.Context) error {
			var err error
			if err := engine.ValidateRunExecution(ctx, sw); err != nil {
				return err
			}
			resp, err = b.sessions.Manager.Submissions.HostTurnWithAdmission(ctx, sid, sessionstore.PromptSubmissionOriginLoopWake, in, engine.RunAdmission(runID, sid, func() { admitted = true }))
			return err
		}
		var runErr error
		if coordinator := b.sessions.Manager.Coordinator; coordinator != nil && coordinator.Runtime != nil {
			runErr = coordinator.Runtime.CoordinatorLoop().Nudges.RunWatchWake(turnCtx, sid, "standing_watch", dispatch)
		} else {
			runErr = dispatch(turnCtx)
		}
		status, owed := watchRunOutcome(resp, runErr, admitted)
		if owed {
			slog.WarnContext(runCtx, "standing watch run waits for its turn", "run_id", runID, "session_id", sid, "err", runErr)
			return
		}
		if status == watch.RunFailed {
			slog.WarnContext(runCtx, "standing watch run turn failed", "run_id", runID, "session_id", sid, "admitted", admitted, "err", runErr)
		}
		_ = finish(status)
	}(run.RunID, sessionID)
	return watch.StandingRunDispatchOutcome{SessionID: sessionID}, nil
}

// watchRunOutcome returns how a run ends with its turn. An admitted run whose
// turn did not begin is owed: it settles with the turn its receipt stands for.
func watchRunOutcome(resp *promptresult.Result, err error, admitted bool) (status watch.WatchRunStatus, owed bool) {
	var daily *watch.DailyCapReachedError
	var unbegun *loopwake.UnbegunTurnError
	switch {
	case errors.Is(err, watch.ErrStandingBusy):
		return watch.RunPending, false
	case errors.As(err, &daily):
		return watch.RunSkippedDailyCap, false
	case errors.Is(err, watch.ErrStandingWithdrawn) || errors.Is(err, watch.ErrSessionStopped):
		return watch.RunCanceled, false
	case errors.Is(err, cost.ErrWatchAccounting) || errors.Is(err, spendguard.ErrCeiling) || (resp != nil && resp.Outcome == promptresult.OutcomeSpendLimit):
		return watch.RunFenced, false
	case errors.Is(err, lifecycle.ErrStopping):
		return watch.RunCanceled, false
	case admitted && errors.As(err, &unbegun):
		return "", true
	case err != nil || !admitted:
		return watch.RunFailed, false
	default:
		return watch.RunCompleted, false
	}
}
