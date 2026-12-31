package sweeps

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/lycaon/lycaon/internal/homestart"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// Draining the host joins preparation and prompt execution. The durable
// result for this request distinguishes successful work from a failed turn.
func (s *conformanceSweep) checkAcceptedChat(ctx context.Context, ex conformanceExchange) error {
	if err := sessionSettle(ctx, s); err != nil {
		return fmt.Errorf("settle accepted chat work: %w", err)
	}
	switch ex.req.op.ID {
	case "createSession":
		var req wire.CreateSessionRequest
		var accepted wire.Session
		if json.Unmarshal(ex.req.body, &req) != nil || json.Unmarshal(ex.body, &accepted) != nil ||
			req.ProjectID == "" || accepted.ProjectID != req.ProjectID || accepted.ID == "" {
			return fmt.Errorf("missing session receipt for requested project")
		}
		session, err := s.host.Store.Sessions.Get(ctx, accepted.ID)
		if err != nil {
			return fmt.Errorf("read prepared session: %w", err)
		}
		if session == nil || session.ID != accepted.ID || session.ProjectID != req.ProjectID {
			return fmt.Errorf("prepared session does not match receipt")
		}
		if session.Status != wire.SessionStatusIdle {
			return fmt.Errorf("prepared session status %q", session.Status)
		}
	case "sendPrompt":
		var req wire.PromptRequest
		var accepted wire.PromptAcceptedResponse
		if json.Unmarshal(ex.req.body, &req) != nil || json.Unmarshal(ex.body, &accepted) != nil ||
			accepted.OperationID != req.OperationID {
			return fmt.Errorf("missing prompt receipt for requested operation")
		}
		return s.checkCompletedSubmission(ctx, ex.req.params["id"], req.OperationID, accepted.MessageID)
	case "invokeSessionCommand":
		// The sweep invokes an editor action that submits a prompt.
		var req wire.CommandInvokeRequest
		var accepted wire.CommandInvokeResponse
		if json.Unmarshal(ex.req.body, &req) != nil || json.Unmarshal(ex.body, &accepted) != nil ||
			accepted.Status != "accepted" || accepted.Error != nil {
			return fmt.Errorf("missing accepted editor action receipt")
		}
		return s.checkCompletedSubmission(ctx, ex.req.params["id"], req.OperationID, accepted.MessageID)
	case "cancelWorker":
		id := ex.req.params["id"]
		var accepted wire.WorkerTask
		if id == "" || json.Unmarshal(ex.body, &accepted) != nil || accepted.ID != id {
			return fmt.Errorf("missing cancellation receipt for requested worker")
		}
		task, found, err := s.host.Workers.Tasks.ReadTask(ctx, id)
		if err != nil {
			return fmt.Errorf("read canceled worker: %w", err)
		}
		if !found || task == nil || task.ID != id {
			return fmt.Errorf("requested worker missing after cancellation")
		}
		if task.Status != wire.WorkerStatusCanceled {
			return fmt.Errorf("worker status after cancellation %q", task.Status)
		}
	case "reserveHomeStart":
		return s.checkBoundHomeStart(ctx, ex)
	default:
		return fmt.Errorf("unknown accepted chat operation %q", ex.req.op.ID)
	}
	return nil
}

func (s *conformanceSweep) checkCompletedSubmission(ctx context.Context, sessionID, operationID, messageID string) error {
	if sessionID == "" || operationID == "" || messageID != operationID {
		return fmt.Errorf("submitted message does not match requested operation")
	}
	row, err := s.host.Store.Submissions.GetPromptSubmission(ctx, operationID)
	if err != nil {
		return fmt.Errorf("read accepted submission: %w", err)
	}
	if row == nil || row.ID != operationID || row.SessionID != sessionID {
		return fmt.Errorf("accepted submission missing from requested session")
	}
	if row.Status != sessionstore.PromptSubmissionComplete {
		return fmt.Errorf("accepted submission status %q", row.Status)
	}
	return nil
}

// Reservation ends with a prepared chat. Sending the first prompt is a
// separate client action and the reissue recipe needs it unadmitted.
func (s *conformanceSweep) checkBoundHomeStart(ctx context.Context, ex conformanceExchange) error {
	id := ex.req.params["launch_id"]
	var accepted wire.HomeStart
	if id == "" || json.Unmarshal(ex.body, &accepted) != nil || accepted.LaunchID != id {
		return fmt.Errorf("missing reservation receipt for requested launch")
	}
	op := s.op("getHomeStart")
	if op == nil {
		return fmt.Errorf("getHomeStart unavailable for reservation check")
	}
	read := s.send(ctx, conformanceRequest{op: op, probe: "reservation completion", params: ex.req.params})
	if read.status != http.StatusOK {
		return fmt.Errorf("read reserved launch: %s", read.outcome())
	}
	var launch wire.HomeStart
	if json.Unmarshal(read.body, &launch) != nil || launch.LaunchID != id {
		return fmt.Errorf("reserved launch does not match receipt")
	}
	if launch.Phase != string(homestart.ProgressSessionBound) || launch.Failure != nil ||
		launch.ProjectID == "" || launch.SessionID == "" || launch.SessionStatus != wire.SessionStatusIdle {
		return fmt.Errorf("reserved launch phase %q, failure present %t, session status %q",
			launch.Phase, launch.Failure != nil, launch.SessionStatus)
	}
	return nil
}
