package store

import (
	"context"
	"reflect"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/pkg/api"
)

// unsummarizedMessageFields and unsummarizedResultFields are what a row records
// for the host and the chat alone. Neither a summary nor a request reads them,
// so writing them leaves everything derived from the row valid.
var unsummarizedMessageFields = api.DeclareFields[api.Message](api.FieldSet{
	"Seq":            "the mutation clock orders patches",
	"NavigationRefs": "links are resolved for the chat",
	"SourceContext":  "source locations are kept for the chat",
})

var unsummarizedResultFields = api.DeclareFields[api.ToolResult](api.FieldSet{
	"FilesChanged":      "a detached command's file changes arrive after its result was read",
	"FileEdits":         "a detached command's file changes arrive after its result was read",
	"FileEditsOmitted":  "a detached command's file changes arrive after its result was read",
	"FileEditPreviews":  "previews are projected for the chat",
	"PromotionPreviews": "previews are projected for the chat",
	"CardFacts":         "card facts are never part of the model's tool result",
})

func clearFields(target reflect.Value, fields api.FieldSet) {
	for i := range target.NumField() {
		if fields.Has(target.Type().Field(i).Name) {
			target.Field(i).SetZero()
		}
	}
}

// compactionSource is the row as a summary and a request read it.
func compactionSource(msg api.Message) api.Message {
	clearFields(reflect.ValueOf(&msg).Elem(), unsummarizedMessageFields)
	if msg.ToolResult != nil {
		result := *msg.ToolResult.AsModelReads()
		clearFields(reflect.ValueOf(&result).Elem(), unsummarizedResultFields)
		msg.ToolResult = &result
	}
	return msg
}

// settleCompactionSource decides what a rewrite of before means for the stored
// summaries over it. A redaction removes them, since their text may repeat the
// value. Another change of what they read leaves them behind the row, to be
// repaired page by page. Any other write keeps them current.
func settleCompactionSource(ctx context.Context, qtx *db.Queries, before api.Message, sessionID string, seq int64, redacted bool) error {
	if redacted {
		if err := qtx.InvalidateMessageCompactionView(ctx, db.InvalidateMessageCompactionViewParams{SessionID: sessionID, MessageID: before.ID}); err != nil {
			return err
		}
		removed, err := qtx.InvalidateMessagePendingCompaction(ctx, db.InvalidateMessagePendingCompactionParams{SessionID: sessionID, Ord: before.Ord})
		if err != nil || removed == 0 {
			return err
		}
		return qtx.DeletePendingCompactionSpillRefs(ctx, sessionID)
	}
	after, err := readMessageByIDTx(ctx, qtx, sessionID, before.ID)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(compactionSource(before), compactionSource(after)) {
		return nil
	}
	return advanceCompactionSource(ctx, qtx, sessionID, before, seq)
}

// advanceCompactionSource keeps stored summaries current across a write that
// changed nothing they read.
func advanceCompactionSource(ctx context.Context, qtx *db.Queries, sessionID string, before api.Message, seq int64) error {
	if err := qtx.AdvanceCompactionViewSource(ctx, db.AdvanceCompactionViewSourceParams{
		Seq: seq, SessionID: sessionID, Ord: before.Ord, PreviousSeq: before.Seq,
	}); err != nil {
		return err
	}
	return qtx.AdvancePendingCompactionSource(ctx, db.AdvancePendingCompactionSourceParams{
		Seq: seq, SessionID: sessionID, Ord: before.Ord, PreviousSeq: before.Seq,
	})
}

// CompactionSourceChanges names the covered rows rewritten since the view was
// built, oldest first. It answers false when the view's boundary row is gone.
func (s *sqlCompaction) CompactionSourceChanges(ctx context.Context, sessionID string, view CompactionView) ([]string, bool, error) {
	if view.CoveredThroughOrd > 0 {
		boundary, err := s.core.queries.GetMessageOrdAndTS(ctx, db.GetMessageOrdAndTSParams{SessionID: sessionID, ID: view.CoveredThroughID})
		if db.IsNoRows(err) {
			return nil, false, nil
		}
		if err != nil {
			return nil, false, err
		}
		if boundary.Ord != view.CoveredThroughOrd {
			return nil, false, nil
		}
	}
	ids, err := s.core.queries.ListCompactionSourceMutations(ctx, db.ListCompactionSourceMutationsParams{
		SessionID: sessionID, Ord: view.CoveredThroughOrd, Seq: view.SourceSeq,
	})
	return ids, err == nil, err
}
