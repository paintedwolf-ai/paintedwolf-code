package execution

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/session/lifecycle"
	"github.com/lycaon/lycaon/internal/session/promptinput"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/pkg/api"
)

type turnFinalizingCheckpoint struct {
	FinalOutputID string               `json:"final_output_id,omitempty"`
	Result        *promptresult.Result `json:"result,omitempty"`
}

func (m *Journal) Begin(ctx context.Context, sess *api.Session, in promptinput.Input) (store.TurnExecution, error) {
	if m == nil || m.store == nil || sess == nil {
		return store.TurnExecution{}, fmt.Errorf("turn store unavailable")
	}
	raw, err := json.Marshal(in)
	if err != nil {
		return store.TurnExecution{}, fmt.Errorf("encode durable turn input: %w", err)
	}
	submissionIDs := append([]string(nil), in.SubmissionIDs...)
	if id := strings.TrimSpace(in.SubmissionID); id != "" && len(submissionIDs) == 0 {
		submissionIDs = append(submissionIDs, id)
	}
	origin, err := durableTurnOrigin(sess, in)
	if err != nil {
		return store.TurnExecution{}, err
	}
	return m.store.BeginTurn(ctx, store.TurnStart{
		ID:            uuid.NewString(),
		SessionID:     sess.ID,
		ProjectID:     sess.ProjectID,
		Origin:        origin,
		InputJSON:     string(raw),
		SubmissionIDs: submissionIDs,
		WorkerJobID:   strings.TrimSpace(in.WorkerJobID),
	})
}

func durableTurnOrigin(sess *api.Session, in promptinput.Input) (store.TurnOrigin, error) {
	if sess != nil && sess.IsWorkerChild() {
		if in.IsHostTurn() {
			// The host opens a continuation round, but the turn is the worker's own work.
			if origin, _ := in.HostSignal.Kind.HostTurnOrigin(); store.TurnOrigin(origin) != store.TurnOriginWorker {
				return store.TurnOriginWorkerCloseout, nil
			}
		}
		return store.TurnOriginWorker, nil
	}
	if !in.IsHostTurn() {
		return store.TurnOriginUser, nil
	}
	origin, ok := in.HostSignal.Kind.HostTurnOrigin()
	if !ok {
		return "", fmt.Errorf("execution: host signal kind %q opens no host turn", in.HostSignal.Kind)
	}
	return store.TurnOrigin(origin), nil
}

func FinalizingCheckpoint(sessionID, messageID, finalOutputID string) (string, error) {
	var result *promptresult.Result
	if messageID = strings.TrimSpace(messageID); messageID != "" {
		result = &promptresult.Result{
			MessageID: messageID,
		}
	}
	raw, err := json.Marshal(turnFinalizingCheckpoint{
		FinalOutputID: strings.TrimSpace(finalOutputID), Result: result,
	})
	if err != nil {
		return "", fmt.Errorf("encode turn finalizing checkpoint: %w", err)
	}
	return string(raw), nil
}

func (m *Journal) Finish(
	ctx context.Context,
	execution store.TurnExecution,
	finalOutputID string,
	resp *promptresult.Result,
	runErr error,
) error {
	ctx = context.WithoutCancel(ctx) // A canceled turn still needs its durable terminal record.
	status := store.TurnStatusComplete
	failure := ""
	continuationHandoff := false
	stoppedBy := store.TurnStop("")
	if runErr != nil {
		status = store.TurnStatusFailed
		failure = runErr.Error()
		if source := lifecycle.CancellationSource(runErr); source != "" {
			status = store.TurnStatusInterrupted
			gateStopping := false
			if m.gate != nil {
				stopping, err := m.gate.InProgress(ctx, execution.Turn.SessionID)
				gateStopping = err != nil || stopping
			}
			userStopped := source == api.TurnCancellationSourceUser ||
				gateStopping ||
				(m.lifetime != nil && m.lifetime.UserStoppedTurn(execution.Turn.SessionID))
			if lifecycle.IsHostContinuation(runErr) && !userStopped {
				continuationHandoff = true
			}
			stoppedBy = turnStop(source)
		}
	}
	resultJSON := ""
	if resp != nil {
		raw, err := json.Marshal(resp)
		if err != nil {
			return fmt.Errorf("encode durable turn result: %w", err)
		}
		resultJSON = string(raw)
	}
	if err := m.store.SettleTurnWithHandoff(
		ctx, execution.Turn.ID, execution.Attempt.ID, status, continuationHandoff,
		strings.TrimSpace(finalOutputID), resultJSON, failure, stoppedBy,
	); err != nil {
		return fmt.Errorf("%w: %w", store.ErrSettlementPending, err)
	}
	if m.lifetime != nil {
		m.lifetime.ClearUserStopped(execution.Turn.SessionID)
	}
	return nil
}

func turnStop(source api.TurnCancellationSource) store.TurnStop {
	switch source {
	case api.TurnCancellationSourceUser:
		return store.TurnStopPerson
	case api.TurnCancellationSourceShutdown:
		return store.TurnStopAppExit
	case api.TurnCancellationSourceHost:
	}
	return ""
}
