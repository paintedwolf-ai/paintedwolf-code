package promptadmin

import (
	"context"
	"errors"

	"github.com/lycaon/lycaon/internal/actionoutcome"
	"github.com/lycaon/lycaon/internal/bootrecovery"
	"github.com/lycaon/lycaon/internal/observability"
	sessionexecution "github.com/lycaon/lycaon/internal/session/execution"
	"github.com/lycaon/lycaon/internal/session/lifecycle"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/submissions"
	"github.com/lycaon/lycaon/internal/usernotice"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func renderPromptHostError(catalog *usernotice.Catalog, err error, hasProgress bool) wire.SessionHostError {
	code := promptHostErrorCode(err)
	ctx := usernotice.ContextFromPromptError(err)
	if ctx == nil {
		ctx = make(map[string]any)
	}
	ctx[usernotice.ContextTurnProgress] = usernotice.TurnProgressNone
	if hasProgress {
		ctx[usernotice.ContextTurnProgress] = usernotice.TurnProgressMade
	}
	return catalog.HostError(code, ctx)
}

func promptHostErrorCode(err error) wire.NoticeCode {
	return actionoutcome.PromptFailureCode(err)
}

func shouldPublishPromptHostError(err error) bool {
	if err == nil {
		return false
	}
	// Stopped and active submissions are not host errors.
	return !errors.Is(err, actionoutcome.ErrNoRequest) && lifecycle.CancellationSource(err) == "" &&
		!errors.Is(err, submissions.ErrInFlight)
}

// Compile-time check for the host-turn failure callback.
var _ sessionexecution.TurnFailureSink = (*Execution)(nil).PublishTurnFailure

func (s *Execution) PublishTurnFailure(ctx context.Context, sessionID string, err error) {
	err = sessionexecution.UnreportedTurnFailure(err)
	if !shouldPublishPromptHostError(err) {
		return
	}
	sess, getErr := s.SessionQueries.Get(ctx, sessionID)
	if getErr != nil {
		return
	}
	projectKey := sess.ProjectID
	hostErr := renderPromptHostError(s.responses.Notices, err, failedTurnProgress(ctx, s.TranscriptQueries, sessionID))
	s.EventPublisher.PublishSessionHostError(ctx, projectKey, sessionID, hostErr)
}

// failedTurnProgress reports whether a failed turn may have produced effects. A
// transcript that cannot be read may hold tool effects, so only a read
// transcript can rule progress out and offer a plain retry.
func failedTurnProgress(ctx context.Context, st TranscriptHistory, sessionID string) bool {
	msgs, err := st.GetMessages(ctx, sessionID)
	if err != nil {
		return true
	}
	return sessionMessagesHaveTurnProgress(msgs)
}

// sessionMessagesHaveTurnProgress reports whether the model or a tool wrote any
// row after the last user ask, by role alone: such a row makes a plain retry
// repeat it, so the person is offered rewind and retry instead.
func sessionMessagesHaveTurnProgress(msgs []wire.Message) bool {
	lastAskIdx := wire.UserIntentBoundary(msgs) - 1
	if lastAskIdx == -1 {
		return false
	}
	for _, m := range msgs[lastAskIdx+1:] {
		if m.Role == wire.MessageRoleAssistant || m.Role == wire.MessageRoleTool {
			return true
		}
	}
	return false
}

func (s *Execution) ResumePromptSubmission(parent context.Context, sessionID string, row *store.PromptSubmission) {
	if row == nil || row.Status != store.PromptSubmissionQueued {
		return
	}
	s.runPromptAsync(parent, sessionID, row.ID)
}

func (s *Execution) runPromptAsync(parent context.Context, sessionID, submissionID string) {
	s.background.Go(parent, func(ctx context.Context) {
		perf := observability.StartPerformanceOperation("prompt.run", map[string]string{
			"session_id": sessionID, "operation_id": submissionID,
		})
		outcome := "error"
		defer func() { perf.End(outcome) }()
		retentions, retentionErr := s.Attachments.capturePromptAttachmentRetentions(ctx, submissionID)
		perf.Mark("retain_attachments")
		var err error
		if retentionErr == nil {
			_, err = s.Sessions.Submissions.RunPromptSubmission(ctx, submissionID)
		} else {
			err = retentionErr
		}
		perf.Mark("execute")
		cleanupCtx := context.WithoutCancel(ctx)
		if retentionErr != nil {
			if s.responses.Logger != nil {
				s.responses.Logger.WarnContext(cleanupCtx, "capture prompt attachment retentions", "operation_id", submissionID, "error", retentionErr)
			}
			// A receipt left queued would pend forever.
			if abandonErr := s.Sessions.Submissions.AbandonPromptSubmission(cleanupCtx, submissionID, retentionErr); abandonErr != nil && s.responses.Logger != nil {
				s.responses.Logger.WarnContext(cleanupCtx, "abandon unrunnable prompt submission", "operation_id", submissionID, "error", abandonErr)
			}
		} else if cleanupErr := s.Attachments.reconcilePromptAttachmentRetentions(cleanupCtx, retentions); cleanupErr != nil && s.responses.Logger != nil {
			s.responses.Logger.WarnContext(cleanupCtx, "reconcile prompt attachment retentions", "operation_id", submissionID, "error", cleanupErr)
		}
		if err != nil {
			s.PublishTurnFailure(ctx, sessionID, err)
			if errors.Is(err, context.Canceled) {
				outcome = "canceled"
			}
			return
		}
		outcome = "ok"
	})
}

// RecoverPromptSubmissions requeues pending receipts in submission order.
func (s *Execution) RecoverPromptSubmissions(ctx context.Context) error {
	queued, err := s.Sessions.Submissions.RecoverPromptSubmissions(ctx)
	if err != nil {
		return err
	}
	chats := make([]string, 0, len(queued))
	promptsByChat := make(map[string][]string)
	for _, prompt := range queued {
		if _, seen := promptsByChat[prompt.SessionID]; !seen {
			chats = append(chats, prompt.SessionID)
		}
		promptsByChat[prompt.SessionID] = append(promptsByChat[prompt.SessionID], prompt.ID)
	}
	return bootrecovery.Each(ctx, "chat", chats, bootrecovery.Self, func(ctx context.Context, sessionID string) error {
		return s.drainRecoveredPrompts(ctx, sessionID, promptsByChat[sessionID])
	})
}

// drainRecoveredPrompts runs the prompts of one chat. A prompt whose attachments
// cannot be read ends as failed and keeps no other from running.
func (s *Execution) drainRecoveredPrompts(ctx context.Context, sessionID string, promptIDs []string) error {
	var failed error
	retentionSets := make([]promptAttachmentRetentionSet, 0, len(promptIDs))
	for _, promptID := range promptIDs {
		retentions, err := s.Attachments.capturePromptAttachmentRetentions(ctx, promptID)
		if err != nil {
			// A prompt left queued would pend forever.
			failed = errors.Join(failed, err, s.Sessions.Submissions.AbandonPromptSubmission(ctx, promptID, err))
			continue
		}
		retentionSets = append(retentionSets, retentions)
	}
	s.background.Go(ctx, func(drainCtx context.Context) {
		if err := s.Sessions.Submissions.DrainPromptSubmissions(drainCtx, sessionID); err != nil {
			s.PublishTurnFailure(drainCtx, sessionID, err)
		}
		cleanupCtx := context.WithoutCancel(drainCtx)
		for _, retentions := range retentionSets {
			if err := s.Attachments.reconcilePromptAttachmentRetentions(cleanupCtx, retentions); err != nil && s.responses.Logger != nil {
				s.responses.Logger.WarnContext(cleanupCtx, "reconcile recovered prompt attachments", "operation_id", retentions.operationID, "error", err)
			}
		}
	})
	return failed
}
