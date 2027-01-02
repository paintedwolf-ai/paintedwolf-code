package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"reflect"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/sourceref"
	"github.com/lycaon/lycaon/pkg/api"
)

var ErrNavigationContentChanged = errors.New("navigation message content changed")

func NavigationContentHash(content string) string {
	sum := sha256.Sum256([]byte(content))
	return hex.EncodeToString(sum[:])
}

// PatchMessageNavigation changes only the references of a message whose text is
// still the one they were found in.
func (s *sqlTranscript) PatchMessageNavigation(ctx context.Context, sessionID, messageID, contentHash string, expected, refs []api.NavigationReference) (api.Message, error) {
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
	if NavigationContentHash(msg.Content) != contentHash {
		return api.Message{}, ErrNavigationContentChanged
	}
	if !sameReferences(msg.NavigationRefs, expected) || reflect.DeepEqual(msg.NavigationRefs, refs) {
		return msg, nil
	}
	before := msg
	msg.NavigationRefs = refs
	projectID, err := qtx.GetSessionProjectID(ctx, sessionID)
	if err != nil {
		return api.Message{}, err
	}
	msg = screenMessageForStore(messageScreenContext(ctx, projectID, sessionID), msg)
	encoded, err := sourceref.EncodeMetadata(msg.NavigationRefs, msg.SourceContext)
	if err != nil {
		return api.Message{}, err
	}
	seq, err := nextTranscriptSeq(ctx, qtx, sessionID)
	if err != nil {
		return api.Message{}, err
	}
	msg.Seq = seq
	if err := qtx.PatchMessageNavigation(ctx, db.PatchMessageNavigationParams{
		NavigationRefsJson: encoded, Seq: seq, SessionID: sessionID, ID: messageID,
	}); err != nil {
		return api.Message{}, err
	}
	if err := advanceCompactionSource(ctx, qtx, sessionID, before, msg.Seq); err != nil {
		return api.Message{}, err
	}
	observer := messageview.TranscriptMessage(msg)
	if err := core.outbox.EnqueueTx(ctx, tx, api.EventTopicMessage, events.PublishKey{Project: projectID, Session: sessionID}, api.MessageEvent{SessionID: sessionID, Op: api.MessageChangePatch, Seq: seq, Message: observer}); err != nil {
		return api.Message{}, err
	}
	if err := tx.Commit(); err != nil {
		return api.Message{}, err
	}
	core.outbox.Notify()
	return msg, nil
}

// sameReferences treats a message without metadata like one whose metadata lists
// no reference; storing a view makes the second of the first.
func sameReferences(a, b []api.NavigationReference) bool {
	return len(a) == 0 && len(b) == 0 || reflect.DeepEqual(a, b)
}
