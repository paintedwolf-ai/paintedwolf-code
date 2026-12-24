package watch

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/pkg/api"
)

// ChatReadinessCheck answers whether a watch may start a turn in a chat. An
// error means that the answer is not known.
type ChatReadinessCheck func(ctx context.Context, sessionID string) (ChatReadiness, error)

func (e *StandingEngine) chatReadiness(ctx context.Context, projectID, sessionID string) (ChatReadiness, error) {
	var home string
	err := e.store.db.QueryRowContext(ctx, "SELECT project_id FROM sessions WHERE id=?", strings.TrimSpace(sessionID)).Scan(&home)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return ChatGone, nil
	case err != nil:
		return "", err
	case home != strings.TrimSpace(projectID):
		return ChatOtherProject, nil
	}
	check := e.callbacks().ChatReadiness
	if check == nil {
		return "", errors.New("standing watch host unavailable")
	}
	return check(ctx, sessionID)
}

// AdmitToChat reports whether a run may start in its watch's chat now. Otherwise
// it leaves the run waiting, ends it at a spending limit, or pauses the watch
// when the chat is over.
func (e *StandingEngine) AdmitToChat(ctx context.Context, sw StandingWatch, run WatchRun) (bool, error) {
	readiness, err := e.chatReadiness(ctx, sw.ProjectID, sw.Target.SessionID)
	if err == nil {
		if readiness == ChatReady {
			return true, nil
		}
		if readiness == ChatSpendLimit {
			return false, e.FinishDispatch(ctx, run.RunID, run.SessionID, RunFenced)
		}
		if readiness.IsOver() {
			if err = suspendStanding(ctx, e, sw, "target_unavailable"); err == nil {
				return false, nil
			}
		}
	}
	return false, errors.Join(err, e.FinishDispatch(ctx, run.RunID, run.SessionID, RunPending))
}

// requireUsableChat refuses a target chat in which no later turn can start.
func (e *StandingEngine) requireUsableChat(ctx context.Context, projectID string, target api.StandingWatchTarget, message string) error {
	readiness, err := e.chatReadiness(ctx, projectID, target.SessionID)
	if err != nil {
		return err
	}
	if readiness.IsOver() {
		return &ValidationError{Code: policycode.WatchConditionInvalid, Field: "target.session_id", Message: message}
	}
	return nil
}
