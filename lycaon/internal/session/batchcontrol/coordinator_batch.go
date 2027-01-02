package batchcontrol

import (
	"context"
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
	seq := m.Sequence(m.state.ForSessionWithReading(ctx, sess).State)
	agentType = strings.TrimSpace(strings.ToLower(agentType))
	if capable, known := prompts.AgentMutationCapable(agentType); known && capable {
		m.Apply(ctx, sessionID, batch.EventWriterTaskEnqueued, seq)
	}
}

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
	reading := m.state.ForSessionWithReading(ctx, sess)
	state := reading.State
	if state.WorkersUnread != nil || state.WorkflowUnread != nil || !reading.Parent.WholeSetWait("").Satisfied {
		return
	}
	seq := m.Sequence(state)
	if len(state.PendingOverlayIDs) > 0 {
		m.Apply(ctx, sessionID, batch.EventOverlaysPendingIdle, seq)
		return
	}
	msgs, msgErr := m.transcriptStore.GetMessages(ctx, sessionID)
	if msgErr != nil {
		return
	}
	var progressSnapshot progress.Snapshot
	if m.progress != nil {
		var snapErr error
		progressSnapshot, snapErr = m.progress.Snapshot(ctx, sessiontree.Root(sess))
		if snapErr != nil {
			return
		}
	}
	verifyRequired, verifyPassed, _, verifyUnverified := m.verification.WorkflowGateState(ctx, sess, msgs)
	if !workeroutcomes.BatchReadyForSynthesis(state, reading.Parent, progressSnapshot, verifyRequired, verifyPassed || verifyUnverified) {
		return
	}

	if state.BatchPhase == batch.PhaseIntegrate {
		m.IntegrateComplete(ctx, sess, state.WorkerGeneration)
		m.Apply(ctx, sessionID, batch.EventSynthesisReady, seq)
		return
	}
	if len(reading.Parent.SettledWorkers()) > 0 {
		m.Apply(ctx, sessionID, batch.EventSynthesisReady, seq)
	}
}

// IntegrateComplete reminds the agent to try and report what landed, unless an
// answer that knew of it has been given.
func (m *Service) IntegrateComplete(ctx context.Context, sess *api.Session, generation int64) {
	if m == nil || sess == nil {
		return
	}
	report := landingReport{batch: m, sessionID: sess.ID, generation: generation}
	if report.Observed() {
		return
	}
	paths, err := workeroutcomes.ParentSessionMergedWriteChangedPaths(ctx, m.workerQueue, sess.ProjectID, sess.ID)
	env := anchor.Envelope{Observation: report}
	if err == nil && len(paths) > 0 {
		env.PromotedPaths = paths
	}
	m.guidance.Emit(ctx, sess.ID, anchor.OverlayPromoteComplete, env)
}

func (m *Service) DisarmTerminal(ctx context.Context, sessionID string) {
	if m == nil || (m.sessionStore == nil || m.transcriptStore == nil) {
		return
	}
	sess, err := m.sessionStore.Get(ctx, sessionID)
	if err != nil || sess == nil || sess.IsWorkerChild() {
		return
	}
	state := m.state.ForSessionWithReading(ctx, sess).State
	if state.WorkersUnread != nil {
		return
	}
	switch state.BatchPhase {
	case batch.PhaseSynthesize, batch.PhaseClosed:
		m.loop.DisarmTimerBackstop(ctx, sessionID)
	}
}
