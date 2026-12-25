package publication

import (
	"context"

	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

type RunProjector interface {
	AttachRunUI(context.Context, *api.WorkflowRun) error
}

// Runs projects committed workflow revisions into the host event stream.
type Runs struct {
	Events              *events.Publisher
	Sessions            Sessions
	Transactions        runstate.TransactionsRepository
	Projector           RunProjector
	OnPhaseAutoAdvanced func(context.Context, string, string, string, string)
}

// publishedRun projects a run for the stream in the enriched shape REST
// returns, on a copy so publication does not mutate live run state.
func (m *Runs) publishedRun(ctx context.Context, run *api.WorkflowRun) *api.WorkflowRun {
	if run == nil {
		return nil
	}
	projected := *run
	if m.Projector != nil {
		_ = m.Projector.AttachRunUI(ctx, &projected)
	}
	return &projected
}

func (m *Runs) projectOf(ctx context.Context, run *api.WorkflowRun) string {
	if run.ProjectID == "" {
		if sess, err := m.Sessions.Get(ctx, run.SessionID); err == nil && sess != nil {
			return sess.ProjectID
		}
	}
	return run.ProjectID
}

func (m *Runs) mutationEventsOutboxed() bool {
	return m != nil && m.Transactions != nil && m.Transactions.MutationEventsOutboxed()
}

func (m *Runs) PublishSession(ctx context.Context, run *api.WorkflowRun) {
	if m == nil || m.Events == nil || run == nil {
		return
	}
	key := m.projectOf(ctx, run)
	if m.mutationEventsOutboxed() {
		m.Events.RefreshWorkflowDerived(ctx, key, run.SessionID)
		return
	}
	m.Events.PublishWorkflow(ctx, key, run.SessionID, api.WorkflowEvent{
		Event:         api.WorkflowEventKindRunUpdated,
		WorkflowID:    run.WorkflowID,
		WorkflowRunID: run.ID,
		Run:           m.publishedRun(ctx, run),
		Phase:         run.CurrentPhase,
		Status:        string(run.Status),
	})
}

// PublishProjection shows a run whose projection changed while its revision did
// not, so no outboxed event carries it.
func (m *Runs) PublishProjection(ctx context.Context, run *api.WorkflowRun) error {
	projected := *run
	if err := m.Projector.AttachRunUI(ctx, &projected); err != nil {
		return err
	}
	m.Events.PublishWorkflow(ctx, m.projectOf(ctx, run), run.SessionID, api.WorkflowEvent{
		Event:         api.WorkflowEventKindRunUpdated,
		WorkflowID:    run.WorkflowID,
		WorkflowRunID: run.ID,
		Run:           &projected,
		Phase:         run.CurrentPhase,
		Status:        string(run.Status),
	})
	return nil
}

// PublishUnread tells that the record of a run cannot be read, so a client does
// not go on showing its last known state as the present one.
func (m *Runs) PublishUnread(ctx context.Context, run runstate.RunRef) {
	m.Events.PublishWorkflow(ctx, run.ProjectID, run.SessionID, api.WorkflowEvent{
		Event:         api.WorkflowEventKindRunUpdated,
		WorkflowRunID: run.ID,
		RunUnread:     true,
	})
}

func (m *Runs) Publish(ctx context.Context, sess *api.Session, run *api.WorkflowRun) {
	key := run.ProjectID
	if key == "" && sess != nil {
		key = sess.ProjectID
	}
	if m == nil || m.Events == nil {
		return
	}
	if m.mutationEventsOutboxed() {
		m.Events.RefreshWorkflowDerived(ctx, key, run.SessionID)
		return
	}
	m.Events.PublishWorkflow(ctx, key, run.SessionID, api.WorkflowEvent{
		Event:         api.WorkflowEventKindRunUpdated,
		WorkflowID:    run.WorkflowID,
		WorkflowRunID: run.ID,
		Run:           m.publishedRun(ctx, run),
		Phase:         run.CurrentPhase,
		Status:        string(run.Status),
	})
}

func (m *Runs) PublishPhaseAdvanced(ctx context.Context, run *api.WorkflowRun, previousPhase string) {
	if m == nil || run == nil {
		return
	}
	if m.OnPhaseAutoAdvanced != nil && run.Status == api.WorkflowRunStatusRunning {
		m.OnPhaseAutoAdvanced(ctx, run.SessionID, run.ID, previousPhase, run.CurrentPhase)
	}
	key := m.projectOf(ctx, run)
	if m.Events == nil {
		return
	}
	if m.mutationEventsOutboxed() {
		m.Events.RefreshWorkflowDerived(ctx, key, run.SessionID)
		return
	}
	m.Events.PublishWorkflow(ctx, key, run.SessionID, api.WorkflowEvent{
		Event:         api.WorkflowEventKindPhaseAdvanced,
		WorkflowID:    run.WorkflowID,
		WorkflowRunID: run.ID,
		Run:           m.publishedRun(ctx, run),
		PreviousPhase: previousPhase,
		Phase:         run.CurrentPhase,
		Status:        string(run.Status),
	})
}
