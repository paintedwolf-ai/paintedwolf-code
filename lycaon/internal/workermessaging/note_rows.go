package workermessaging

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/workerrecords"
)

// NoteRows applies inserts into the notes relation. A note is stored as a
// message and starts nothing, so it needs no gate and no preparation.
type NoteRows struct {
	Records *workerrecords.Store
}

var _ recordcommits.Service = NoteRows{}

// Why a note is refused when no policy code says it.
const (
	noteTextRequired  = "text_required"
	noteReplyToList   = "reply_to_is_a_list_of_message_numbers"
	noteWorkerClosed  = "worker_closed"
	noteWorkerUnknown = "worker_not_found"
)

// Validate refuses a row that is no message. What the records decide is decided
// when the rows are applied.
func (n NoteRows) Validate(_ context.Context, _ *sql.Tx, _ recordcommits.Commit, requests []recordrelations.WriteRequest) error {
	for _, r := range requests {
		if _, err := noteSpec(r); err != nil {
			return err
		}
	}
	return nil
}

// Apply stores each note in the order the statements asked for.
func (n NoteRows) Apply(ctx context.Context, tx *sql.Tx, c recordcommits.Commit, requests []recordrelations.WriteRequest) ([]recordcommits.RowResult, error) {
	out := make([]recordcommits.RowResult, len(requests))
	records := n.Records.Within(tx)
	actor := workerrecords.Actor{SessionID: c.SessionID, Role: workerrecords.RoleCoordinator, PrincipalID: c.SessionID}
	for i, r := range requests {
		spec, err := noteSpec(r)
		if err != nil {
			return nil, err
		}
		workerID, _ := r.Values["worker_id"].(string)
		op := workerrecords.Op{ID: fmt.Sprintf("notes:%s:%s/%d/%d", c.SessionID, c.OperationID, c.Position, r.Position)}
		sent, err := records.AppendMessage(ctx, actor, op, workerID, spec)
		if err != nil {
			return nil, noteRefusal(r, workerID, spec, err)
		}
		out[i] = recordcommits.RowResult{RowID: sent.MessageID, Changed: true, Round: sent.RoundOrdinal}
	}
	return out, nil
}

func noteSpec(r recordrelations.WriteRequest) (workerrecords.MessageSpec, error) {
	refuse := func(reason string) (workerrecords.MessageSpec, error) {
		return workerrecords.MessageSpec{}, &recordrelations.RequestInvalidError{Table: string(r.Relation), Reason: reason}
	}
	if r.Op != recordrelations.RequestInsert {
		return workerrecords.MessageSpec{}, fmt.Errorf("notes rows do not take %s", r.Op)
	}
	id, _ := r.ID.(string)
	text, _ := r.Values["text"].(string)
	text = strings.TrimSpace(text)
	if text == "" {
		return refuse(noteTextRequired)
	}
	spec := workerrecords.MessageSpec{ID: id, Body: text, Note: true}
	switch replyTo := r.Values["reply_to"].(type) {
	case nil:
	case string:
		if json.Unmarshal([]byte(replyTo), &spec.ReplyTo) != nil {
			return refuse(noteReplyToList)
		}
	default:
		return refuse(noteReplyToList)
	}
	return spec, nil
}

// noteRefusal makes a decision about a message one about its row. An error that
// decides nothing stays as it is.
func noteRefusal(r recordrelations.WriteRequest, workerID string, spec workerrecords.MessageSpec, err error) error {
	coded := func(code policycode.Code, data map[string]any) error {
		return &recordrelations.RequestRefusedError{Relation: r.Relation, Position: r.Position, Code: code, Data: data}
	}
	var tooLarge *workerrecords.MessageTooLargeError
	switch {
	case errors.As(err, &tooLarge):
		reject := toolrejection.WorkerMessageTooLarge("command", "text", tooLarge.Bytes, tooLarge.Cap)
		return coded(reject.Code, reject.Data)
	case errors.Is(err, workerrecords.ErrReplyUnknown):
		return coded(policycode.MessageCoordinatorReplyUnknown, map[string]any{"reply_to": spec.ReplyTo})
	case errors.Is(err, workerrecords.ErrWorkerClosed):
		return &recordrelations.RequestInvalidError{Table: string(r.Relation), Reason: noteWorkerClosed, RowID: workerID}
	case errors.Is(err, workerrecords.ErrWorkerNotFound):
		return &recordrelations.RequestInvalidError{Table: string(r.Relation), Reason: noteWorkerUnknown, RowID: workerID}
	default:
		return err
	}
}
