package worker

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

// NoteRows applies writes to the notes relation: what a worker tells its
// coordinator, and what the coordinator tells a worker without directing it.
type NoteRows struct {
	Records *workerrecords.Store
	// NeedsReply wakes the coordinator for a running job's message.
	NeedsReply func(ctx context.Context, parentID, jobID string)
}

var (
	_ recordcommits.Service  = (*NoteRows)(nil)
	_ recordcommits.Notified = (*NoteRows)(nil)
)

// noteArgs states a note for the rules that judge it.
func noteArgs(r recordrelations.WriteRequest) (map[string]any, error) {
	args := map[string]any{}
	for _, column := range []string{"worker_id", "text", "reply_to"} {
		text, err := workerRowText(r, column)
		if err != nil {
			return nil, rowRefusal(r, err)
		}
		if text != "" {
			args[column] = text
		}
	}
	args["needs_reply"] = r.Values["needs_reply"] == int64(1)
	return args, nil
}

// Act states the message.
func (*NoteRows) Act(r recordrelations.WriteRequest) (recordcommits.Act, error) {
	args, err := noteArgs(r)
	return recordcommits.Act{Args: args}, err
}

// Validate refuses a message without text and an answer to something that is no
// message number. What the records decide is decided when the row is applied.
func (*NoteRows) Validate(_ context.Context, _ *sql.Tx, _ recordcommits.Commit, _ recordcommits.Owed, requests []recordrelations.WriteRequest) error {
	for _, r := range requests {
		if _, err := noteSpec(r); err != nil {
			return rowRefusal(r, err)
		}
	}
	return nil
}

func noteSpec(r recordrelations.WriteRequest) (workerrecords.MessageSpec, error) {
	invalid := func(column, reason string) error {
		return &toolrejection.ToolReject{Code: policycode.ToolArgsInvalid, Data: map[string]any{"field": column, "reason": reason}}
	}
	text, err := workerRowText(r, "text")
	if err != nil {
		return workerrecords.MessageSpec{}, err
	}
	if text = strings.TrimSpace(text); text == "" {
		return workerrecords.MessageSpec{}, invalid("text", "required")
	}
	id, _ := r.ID.(string)
	spec := workerrecords.MessageSpec{ID: id, Body: text, NeedsReply: r.Values["needs_reply"] == int64(1)}
	replies, err := workerRowText(r, "reply_to")
	if err != nil || replies == "" {
		return spec, err
	}
	if json.Unmarshal([]byte(replies), &spec.ReplyTo) != nil {
		return spec, invalid("reply_to", "expected_json")
	}
	return spec, nil
}

// Apply stores the messages.
func (n *NoteRows) Apply(ctx context.Context, tx *sql.Tx, c recordcommits.Commit, requests []recordrelations.WriteRequest) ([]recordcommits.RowResult, error) {
	out := make([]recordcommits.RowResult, len(requests))
	for i, r := range requests {
		var err error
		if out[i], err = n.send(ctx, n.Records.Within(tx), c, r); err != nil {
			return nil, rowRefusal(r, err)
		}
	}
	return out, nil
}

func (n *NoteRows) send(ctx context.Context, records *workerrecords.Store, c recordcommits.Commit, r recordrelations.WriteRequest) (recordcommits.RowResult, error) {
	spec, err := noteSpec(r)
	if err != nil {
		return recordcommits.RowResult{}, err
	}
	actor := workerrecords.Actor{SessionID: c.SessionID, Role: workerrecords.RoleWorker, PrincipalID: c.SessionID}
	var to workerrecords.Worker
	if named, _ := r.Values["worker_id"].(string); named == "" {
		to, err = records.Self(ctx, actor)
	} else {
		actor, spec.Note = rowActor(c), true
		to, err = workerops.ResolveWorker(ctx, records, actor, named)
	}
	if err != nil {
		return recordcommits.RowResult{}, err
	}
	op := workerrecords.Op{ID: fmt.Sprintf("notes:%s:%s/%d/%d", c.SessionID, c.OperationID, c.Position, r.Position)}
	receipt, err := records.AppendMessage(ctx, actor, op, to.ID, spec)
	var tooLarge *workerrecords.MessageTooLargeError
	switch {
	case errors.As(err, &tooLarge):
		return recordcommits.RowResult{}, toolrejection.WorkerMessageTooLarge("text", tooLarge.Bytes, tooLarge.Cap)
	case errors.Is(err, workerrecords.ErrReplyUnknown):
		return recordcommits.RowResult{}, &toolrejection.ToolReject{Code: policycode.NoteReplyUnknown, Data: map[string]any{"reply_to": r.Values["reply_to"]}}
	case err != nil:
		return recordcommits.RowResult{}, ToolRejectFromError(ctx, "notes.insert", to.Name, "", err)
	}
	out := recordcommits.RowResult{RowID: receipt.MessageID, Changed: true, Round: receipt.RoundOrdinal}
	if !spec.Note {
		if out.Facts, err = literaljson.Marshal(api.CoordinatorNote{Text: spec.Body, NeedsReply: spec.NeedsReply}); err != nil {
			return recordcommits.RowResult{}, err
		}
	}
	// Only a worker's question has somebody to wake.
	if !spec.Note && spec.NeedsReply {
		out.JobID = receipt.JobID
	}
	return out, nil
}

// Committed wakes the coordinator for a question. A wake that fails is no loss:
// the coordinator's next turn lists the question as waiting.
func (n *NoteRows) Committed(ctx context.Context, c recordcommits.Commit, rows []recordcommits.RowResult) {
	for _, row := range rows {
		if row.JobID == "" || n.NeedsReply == nil {
			continue
		}
		asking, err := n.Records.Self(ctx, workerrecords.Actor{SessionID: c.SessionID, Role: workerrecords.RoleWorker, PrincipalID: c.SessionID})
		if err != nil {
			slog.WarnContext(ctx, "coordinator was not woken for a worker's question", "component", "note_rows", "job_id", row.JobID, "error", err)
			continue
		}
		n.NeedsReply(ctx, asking.SessionID, row.JobID)
	}
}
