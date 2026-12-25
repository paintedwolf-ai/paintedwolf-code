package batchcontrol

import (
	"context"
	"log/slog"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/batch"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/session/promptinput"
	sessiontree "github.com/lycaon/lycaon/internal/session/tree"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/pkg/api"
)

func (m *Service) Apply(ctx context.Context, sessionID string, ev batch.Event, eventSeq int) {
	if m == nil || m.workflows == nil {
		return
	}
	_ = m.workflows.ApplyCoordinatorBatchEvent(ctx, sessionID, ev, eventSeq)
}

func (m *Service) Sequence(state surface.ImplementSessionState) int {
	return state.BatchSeq
}

func (m *Service) VisibleUser(ctx context.Context, sessionID string, msg api.Message) {
	if m == nil || !promptinput.VisibleIntent(msg) {
		return
	}
	m.Apply(ctx, sessionID, batch.EventVisibleUserMessage, 0)
}

func (m *Service) TaskEnqueued(ctx context.Context, sessionID, agentType string) {
	if m == nil || (m.sessionStore == nil || m.transcriptStore == nil) {
		return
	}
	sess, err := m.sessionStore.Get(ctx, sessionID)
	if err != nil || sess == nil || sess.IsWorkerChild() {
		return
	}
	state := m.state.ForSession(ctx, sess)
	seq := m.Sequence(state)
	agentType = strings.TrimSpace(strings.ToLower(agentType))
	if capable, known := prompts.AgentMutationCapable(agentType); known && capable {
		m.Apply(ctx, sessionID, batch.EventWriterTaskEnqueued, seq)
	}
}

// ReconcileCoordinatorBatchFromLedgerForTest drives batch reconcile for unit tests.

// Reconcile is the single host path for batch phase and
// overlay-integrate completion derived from the worker job ledger.
func (m *Service) Reconcile(ctx context.Context, sessionID string) {
	if m == nil || (m.sessionStore == nil || m.transcriptStore == nil) {
		return
	}
	sess, err := m.sessionStore.Get(ctx, sessionID)
	if err != nil || sess == nil || sess.IsWorkerChild() {
		return
	}
	state := m.state.ForSession(ctx, sess)
	if state.WorkerReadUnknown {
		return
	}
	seq := m.Sequence(state)
	cycleIdle := func() (bool, error) {
		if cycleState, ok := m.state.(interface {
			WorkerCycleIdle(context.Context, *api.Session, string) (bool, error)
		}); ok {
			return cycleState.WorkerCycleIdle(ctx, sess, "")
		}
		return workeroutcomes.ParentSessionWorkerCycleIdle(ctx, m.workerQueue, sess.ProjectID, sessionID, "")
	}

	if len(state.PendingOverlayIDs) > 0 {
		idle, idleErr := cycleIdle()
		if idleErr == nil && idle {
			m.Apply(ctx, sessionID, batch.EventOverlaysPendingIdle, seq)
		}
		return
	}

	idle, err := cycleIdle()
	if err != nil || !idle {
		return
	}
	msgs, msgErr := m.transcriptStore.GetMessages(ctx, sessionID)
	if msgErr != nil {
		return
	}
	rounds, _, roundsErr := m.state.WorkerRounds(ctx, sessionID)
	if roundsErr != nil {
		return
	}
	if len(workeroutcomes.WorkersNeedingCoordinator(rounds)) > 0 {
		return
	}
	if state.WorkersInFlight > 0 {
		return
	}
	var progressSnapshot progress.Snapshot
	if m.progress != nil {
		var snapErr error
		progressSnapshot, snapErr = m.progress.Snapshot(ctx, sessiontree.RootID(ctx, m.sessionStore, sess.ID))
		if snapErr != nil {
			return
		}
	}
	verifyRequired, verifyPassed, _, verifyUnverified := m.verification.WorkflowGateState(ctx, sess, msgs)
	if !workeroutcomes.BatchReadyForSynthesis(state, rounds, progressSnapshot, verifyRequired, verifyPassed || verifyUnverified) {
		return
	}

	if state.BatchPhase == batch.PhaseIntegrate {
		if err := m.IntegrateComplete(ctx, sess, sessionID); err != nil {
			slog.WarnContext(ctx, "integration not finished: landed worker changes unread", "session_id", sessionID, "error", err)
			return
		}
		m.Apply(ctx, sessionID, batch.EventSynthesisReady, seq)
		return
	}
	if workeroutcomes.HasSettledWorkerCompletion(rounds) {
		m.Apply(ctx, sessionID, batch.EventSynthesisReady, seq)
	}
}

func (m *Service) IntegrateComplete(ctx context.Context, sess *api.Session, sessionID string) error {
	if m == nil || sess == nil {
		return nil
	}
	paths, err := workeroutcomes.ParentSessionMergedWriteChangedPaths(ctx, m.workerQueue, sess.ProjectID, sess.ID)
	if err != nil {
		return err
	}
	env := anchor.Envelope{}
	if len(paths) > 0 {
		env.PromotedPaths = paths
	}
	m.guidance.Emit(ctx, sessionID, anchor.OverlayPromoteComplete, env)
	return nil
}

func (m *Service) DisarmTerminal(ctx context.Context, sessionID string) {
	if m == nil || (m.sessionStore == nil || m.transcriptStore == nil) {
		return
	}
	sess, err := m.sessionStore.Get(ctx, sessionID)
	if err != nil || sess == nil || sess.IsWorkerChild() {
		return
	}
	state := m.state.ForSession(ctx, sess)
	if state.WorkerReadUnknown {
		return
	}
	switch state.BatchPhase {
	case batch.PhaseSynthesize, batch.PhaseClosed:
		m.loop.DisarmTimerBackstop(ctx, sessionID)
	}
}
