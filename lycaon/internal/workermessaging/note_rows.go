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

// NoteRows applies inserts into the notes relation: a coordinator's to one of
// its workers, and a worker's to its coordinator. A note starts nothing, so it
// needs no gate and no preparation.
type NoteRows struct {
	Records *workerrecords.Store
	// NeedsReply wakes a coordinator for a question of the worker on jobID.
	NeedsReply func(ctx context.Context, coordinatorID, jobID string)
}

var (
	_ recordcommits.Service  = NoteRows{}
	_ recordcommits.Notified = NoteRows{}
)

// What became of a note's row.
const (
	noteSent       = "sent"
	noteAwaitReply = "awaiting_reply"
)

// Why a note is refused when no policy code says it.
const (
	noteTextRequired  = "text_required"
	noteReplyToList   = "reply_to_is_a_list_of_message_numbers"
	noteNeedsReply    = "needs_reply_is_0_or_1"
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
	actor, self, err := sender(ctx, records, c.SessionID)
	if err != nil {
		return nil, err
	}
	for i, r := range requests {
		spec, err := noteSpec(r)
		if err != nil {
			return nil, err
		}
		workerID := self.ID
		if actor.Role == workerrecords.RoleCoordinator {
			workerID, _ = r.Values["worker_id"].(string)
		}
		op := workerrecords.Op{ID: fmt.Sprintf("notes:%s:%s/%d/%d", c.SessionID, c.OperationID, c.Position, r.Position)}
		sent, err := records.AppendMessage(ctx, actor, op, workerID, spec)
		if err != nil {
			return nil, noteRefusal(r, workerID, spec, err)
		}
		out[i] = recordcommits.RowResult{RowID: sent.MessageID, Changed: true, Round: sent.RoundOrdinal, JobID: sent.JobID, Outcome: noteSent}
		if spec.NeedsReply {
			out[i].Outcome = noteAwaitReply
		}
	}
	return out, nil
}

// Committed wakes the coordinator once for each round that asked it something.
// The question stays listed for the coordinator until it is answered.
func (n NoteRows) Committed(ctx context.Context, c recordcommits.Commit, rows []recordcommits.RowResult) {
	asked := map[string]bool{}
	for _, row := range rows {
		if row.Outcome != noteAwaitReply || row.JobID == "" || asked[row.JobID] || n.NeedsReply == nil {
			continue
		}
		asked[row.JobID] = true
		// The worker is read again because a commit recovered after a crash is
		// answered here too. A lost wake is covered by the listed question.
		if _, self, err := sender(ctx, n.Records, c.SessionID); err == nil {
			n.NeedsReply(ctx, self.SessionID, row.JobID)
		}
	}
}

// sender says as whom a session writes: a worker's own session as that worker,
// any other as a coordinator.
func sender(ctx context.Context, records *workerrecords.Store, sessionID string) (workerrecords.Actor, workerrecords.Worker, error) {
	actor := workerActor(sessionID)
	self, err := records.Self(ctx, actor)
	if errors.Is(err, workerrecords.ErrWorkerNotFound) {
		actor.Role, err = workerrecords.RoleCoordinator, nil
	}
	return actor, self, err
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
	switch needsReply := r.Values["needs_reply"]; needsReply {
	case nil, int64(0):
	case int64(1):
		spec.NeedsReply = true
	default:
		return refuse(noteNeedsReply)
	}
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
