package store

import (
	"context"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/sourceref"
	"github.com/lycaon/lycaon/pkg/api"
)

// withView returns the message's source context carrying view.
func withView(msg api.Message, view api.ViewContext) *api.SourceContext {
	source := api.SourceContext{Locations: []api.NavigationTarget{}}
	if msg.SourceContext != nil {
		source = *msg.SourceContext
	}
	source.View = &view
	return &source
}

func hasView(msg api.Message) bool {
	return msg.SourceContext != nil && msg.SourceContext.View != nil
}

// PatchMessageViewContext records a prompt's view once; a message that already
// carries one keeps it.
func (s *sqlTranscript) PatchMessageViewContext(ctx context.Context, sessionID, messageID string, view api.ViewContext) (api.Message, error) {
	core := s.core
	unlock := core.lockMutation(sessionID)
	defer unlock()
	tx, err := core.db.BeginTx(ctx, nil)
	if err != nil {
		return api.Message{}, err
	}
	defer func() { _ = tx.Rollback() }()
	qtx := core.queries.WithTx(tx)
	msg, err := readMessageByIDTx(ctx, qtx, sessionID, messageID)
	if err != nil {
		return api.Message{}, err
	}
	if hasView(msg) {
		return msg, nil
	}
	before := msg
	msg.SourceContext = withView(msg, view)
	encoded, err := sourceref.EncodeMetadata(msg.NavigationRefs, msg.SourceContext)
	if err != nil {
		return api.Message{}, err
	}
	projectID, err := qtx.GetSessionProjectID(ctx, sessionID)
	if err != nil {
		return api.Message{}, err
	}
	if msg.Seq, err = nextTranscriptSeq(ctx, qtx, sessionID); err != nil {
		return api.Message{}, err
	}
	if err := qtx.PatchMessageNavigation(ctx, db.PatchMessageNavigationParams{
		NavigationRefsJson: encoded, Seq: msg.Seq, SessionID: sessionID, ID: messageID,
	}); err != nil {
		return api.Message{}, err
	}
	if err := advanceCompactionSource(ctx, qtx, sessionID, before, msg.Seq); err != nil {
		return api.Message{}, err
	}
	observer := messageview.TranscriptMessage(msg)
	if err := core.outbox.EnqueueTx(ctx, tx, api.EventTopicMessage, events.PublishKey{Project: projectID, Session: sessionID}, api.MessageEvent{SessionID: sessionID, Op: api.MessageChangePatch, Seq: msg.Seq, Message: observer}); err != nil {
		return api.Message{}, err
	}
	if err := tx.Commit(); err != nil {
		return api.Message{}, err
	}
	core.outbox.Notify()
	return msg, nil
}
