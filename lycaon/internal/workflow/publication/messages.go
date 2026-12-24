package publication

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

type Sessions interface {
	Get(ctx context.Context, id string) (*api.Session, error)
}

type Transcript interface {
	AppendMessages(ctx context.Context, id string, msgs ...api.Message) error
	AppendMessagesWith(ctx context.Context, id string, mutate func(*sql.Tx) ([]api.Message, error)) error
	AppendWorkerNotice(ctx context.Context, id string, msg api.Message, notice api.WorkerResultRef) (api.Message, error)
	MessageEventsOutboxed() bool
}

// Messages admits workflow-stamped transcript rows and publishes committed changes.
type Messages struct {
	SessionStore    Sessions
	TranscriptStore Transcript
	Events          *events.Publisher
	Runs            runstate.RunsRepository
}

func (m *Messages) Append(ctx context.Context, sessionID string, msgs ...api.Message) error {
	if m == nil || (m.SessionStore == nil || m.TranscriptStore == nil) {
		return fmt.Errorf("session store not configured")
	}
	if err := m.TranscriptStore.AppendMessages(ctx, sessionID, msgs...); err != nil {
		return err
	}
	m.PublishAppends(ctx, sessionID, msgs...)
	return nil
}

func (m *Messages) PublishAppends(ctx context.Context, sessionID string, msgs ...api.Message) {
	if m == nil || m.Events == nil || len(msgs) == 0 {
		return
	}
	if (m.SessionStore != nil && m.TranscriptStore != nil) && m.TranscriptStore.MessageEventsOutboxed() {
		return
	}
	key := ""
	if sess, err := m.SessionStore.Get(ctx, sessionID); err == nil && sess != nil {
		key = sess.ProjectID
	}
	if key == "" {
		return
	}
	for _, msg := range msgs {
		if msg.ID == "" {
			continue
		}
		m.Events.PublishMessageAppend(ctx, key, sessionID, msg)
	}
}

// PublishPatch emits an in-place transcript update.
func (m *Messages) PublishPatch(ctx context.Context, sessionID string, msg api.Message) {
	if m == nil || m.Events == nil || msg.ID == "" {
		return
	}
	if (m.SessionStore != nil && m.TranscriptStore != nil) && m.TranscriptStore.MessageEventsOutboxed() {
		return
	}
	key := ""
	if sess, err := m.SessionStore.Get(ctx, sessionID); err == nil && sess != nil {
		key = sess.ProjectID
	}
	if key == "" {
		return
	}
	m.Events.PublishMessagePatch(ctx, key, sessionID, msg)
}

// StampAndAppendMessages sets workflow_run_id on messages while a run is active.
func (m *Messages) StampAndAppendMessages(ctx context.Context, sessionID string, msgs ...api.Message) error {
	if m == nil || (m.SessionStore == nil || m.TranscriptStore == nil) {
		return fmt.Errorf("session store not configured")
	}
	if err := m.stampWorkflowRunID(ctx, sessionID, msgs); err != nil {
		return err
	}
	return m.TranscriptStore.AppendMessages(ctx, sessionID, msgs...)
}

// StampAndAppendSettledResult stores one tool result as StampAndAppendMessages
// does and settles its call in the same transaction.
func (m *Messages) StampAndAppendSettledResult(ctx context.Context, sessionID string, result []api.Message, settle func(*sql.Tx) error) error {
	if m == nil || (m.SessionStore == nil || m.TranscriptStore == nil) {
		return fmt.Errorf("session store not configured")
	}
	if err := m.stampWorkflowRunID(ctx, sessionID, result); err != nil {
		return err
	}
	return m.TranscriptStore.AppendMessagesWith(ctx, sessionID, func(tx *sql.Tx) ([]api.Message, error) {
		return result, settle(tx)
	})
}

// StampAndAppendWorkerNotice sets workflow_run_id on msg while a run is active
// and binds the staged worker notice in the same transcript transaction.
func (m *Messages) StampAndAppendWorkerNotice(ctx context.Context, sessionID string, msg api.Message, notice api.WorkerResultRef) (api.Message, error) {
	if m == nil || (m.SessionStore == nil || m.TranscriptStore == nil) {
		return api.Message{}, fmt.Errorf("session store not configured")
	}
	rows := []api.Message{msg}
	if err := m.stampWorkflowRunID(ctx, sessionID, rows); err != nil {
		return api.Message{}, err
	}
	return m.TranscriptStore.AppendWorkerNotice(ctx, sessionID, rows[0], notice)
}

func (m *Messages) stampWorkflowRunID(ctx context.Context, sessionID string, msgs []api.Message) error {
	active, err := m.Runs.ActiveBySession(ctx, sessionID)
	if err != nil {
		return err
	}
	for i := range msgs {
		if msgs[i].Kind == api.MessageKindWorkflowBoundary {
			continue
		}
		if active != nil && strings.TrimSpace(msgs[i].WorkflowRunID) == "" {
			msgs[i].WorkflowRunID = active.ID
		}
	}
	return nil
}
