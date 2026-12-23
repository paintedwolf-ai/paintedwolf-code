package workerrecords

import (
	"context"

	"github.com/lycaon/lycaon/internal/db"
)

// ReplyState is the lifecycle state of a message's reply request.
type ReplyState string

const (
	ReplyStateWaiting  ReplyState = "waiting"
	ReplyStateAnswered ReplyState = "answered"
	ReplyStateEnded    ReplyState = "ended"
)

// ReplyRequest is one stored reply request row.
type ReplyRequest struct {
	WorkerID  string     `json:"worker_id"`
	Seq       int64      `json:"seq"`
	State     ReplyState `json:"state"`
	ClosedBy  string     `json:"closed_by,omitempty"`
	ClosedAt  string     `json:"closed_at,omitempty"`
	AnswerSeq int64      `json:"answer_seq,omitempty"`
}

func replyRequestFromRow(r db.WorkerReplyRequests) ReplyRequest {
	return ReplyRequest{
		WorkerID:  r.WorkerID,
		Seq:       r.Seq,
		State:     ReplyState(r.State),
		ClosedBy:  r.ClosedBy,
		ClosedAt:  r.ClosedAt.String,
		AnswerSeq: r.AnswerSeq.Int64,
	}
}

// normalizeReplyTargets rejects non-positive sequence numbers and deduplicates
// targets while preserving order.
func normalizeReplyTargets(list []int64) ([]int64, error) {
	if len(list) == 0 {
		return nil, nil
	}
	seen := make(map[int64]struct{}, len(list))
	out := make([]int64, 0, len(list))
	for _, seq := range list {
		if seq <= 0 {
			return nil, ErrReplyUnknown
		}
		if _, ok := seen[seq]; ok {
			continue
		}
		seen[seq] = struct{}{}
		out = append(out, seq)
	}
	return out, nil
}

// validateReplyTargets confirms that every target is an earlier message on the
// same worker, sent by the opposite side, and addressed to the sender.
func validateReplyTargets(ctx context.Context, q *db.Queries, w db.Workers, sd side, targets []int64) error {
	for _, targetSeq := range targets {
		if targetSeq <= 0 || targetSeq >= w.NextMessageSeq {
			return ErrReplyUnknown
		}
		target, err := q.GetWorkerMessageBySeq(ctx, db.GetWorkerMessageBySeqParams{
			WorkerID: w.ID,
			Seq:      targetSeq,
		})
		if db.IsNoRows(err) {
			return ErrReplyUnknown
		}
		if err != nil {
			return err
		}
		switch sd {
		case sideCoordinator:
			if target.SenderRole != string(RoleWorker) || target.RecipientRole != string(RoleCoordinator) {
				return ErrReplyUnknown
			}
		case sideWorker:
			if target.RecipientRole != string(RoleWorker) || target.SenderRole == string(RoleWorker) {
				return ErrReplyUnknown
			}
		default:
			return ErrReplyUnknown
		}
	}
	return nil
}

// recordMessageReplies opens a waiting reply request when needsReply is set,
// stores multi-target reply links, and closes any waiting reply requests named
// in targets inside the caller's transaction.
func recordMessageReplies(ctx context.Context, q *db.Queries, w db.Workers, actor Actor, seq int64, needsReply bool, targets []int64, now string) error {
	if needsReply {
		if err := q.InsertWorkerReplyRequest(ctx, db.InsertWorkerReplyRequestParams{
			WorkerID: w.ID,
			Seq:      seq,
		}); err != nil {
			return err
		}
	}
	for _, targetSeq := range targets {
		if err := q.InsertWorkerMessageReply(ctx, db.InsertWorkerMessageReplyParams{
			WorkerID:   w.ID,
			MessageSeq: seq,
			ReplyToSeq: targetSeq,
		}); err != nil {
			return err
		}
		if _, err := q.AnswerWorkerReplyRequest(ctx, db.AnswerWorkerReplyRequestParams{
			ClosedBy:  actor.PrincipalID,
			ClosedAt:  nullString(now),
			AnswerSeq: nullInt(seq),
			WorkerID:  w.ID,
			Seq:       targetSeq,
		}); err != nil {
			return err
		}
	}
	return nil
}

// attachReplyMetadata hydrates ReplyTo from worker_message_replies and
// ReplyState from worker_reply_requests on a bounded slice of messages from
// the same worker.
func attachReplyMetadata(ctx context.Context, q *db.Queries, workerID string, msgs []Message) error {
	if len(msgs) == 0 {
		return nil
	}
	minSeq, maxSeq := msgs[0].Seq, msgs[0].Seq
	for _, m := range msgs[1:] {
		if m.Seq < minSeq {
			minSeq = m.Seq
		}
		if m.Seq > maxSeq {
			maxSeq = m.Seq
		}
	}
	replyRows, err := q.ListWorkerMessageRepliesRange(ctx, db.ListWorkerMessageRepliesRangeParams{
		WorkerID: workerID,
		MinSeq:   minSeq,
		MaxSeq:   maxSeq,
	})
	if err != nil {
		return err
	}
	repliesByMsg := make(map[int64][]int64, len(replyRows))
	for _, r := range replyRows {
		repliesByMsg[r.MessageSeq] = append(repliesByMsg[r.MessageSeq], r.ReplyToSeq)
	}
	reqRows, err := q.ListWorkerReplyRequestsRange(ctx, db.ListWorkerReplyRequestsRangeParams{
		WorkerID: workerID,
		MinSeq:   minSeq,
		MaxSeq:   maxSeq,
	})
	if err != nil {
		return err
	}
	stateBySeq := make(map[int64]ReplyState, len(reqRows))
	for _, r := range reqRows {
		stateBySeq[r.Seq] = ReplyState(r.State)
	}
	for i := range msgs {
		if targets := repliesByMsg[msgs[i].Seq]; len(targets) > 0 {
			msgs[i].ReplyTo = targets
		}
		if st, ok := stateBySeq[msgs[i].Seq]; ok {
			msgs[i].ReplyState = st
		}
	}
	return nil
}

// ReplyRequests lists all reply request rows for a worker in sequence order.
func (m *Messages) ReplyRequests(ctx context.Context, actor Actor, workerID string) ([]ReplyRequest, error) {
	if err := actor.check(); err != nil {
		return nil, err
	}
	w, _, err := loadWorker(ctx, m.q, actor, workerID)
	if err != nil {
		return nil, err
	}
	rows, err := m.q.ListWorkerReplyRequests(ctx, w.ID)
	if err != nil {
		return nil, err
	}
	out := make([]ReplyRequest, 0, len(rows))
	for _, r := range rows {
		out = append(out, replyRequestFromRow(r))
	}
	return out, nil
}

// RepliesWaitingCount counts open worker-to-coordinator reply requests waiting
// for an answer on workerID.
func (m *Messages) RepliesWaitingCount(ctx context.Context, actor Actor, workerID string) (int, error) {
	if err := actor.check(); err != nil {
		return 0, err
	}
	w, err := coordinatorWorkerAnyState(ctx, m.q, actor, workerID)
	if err != nil {
		return 0, err
	}
	n, err := m.q.CountWaitingCoordinatorReplyRequests(ctx, w.ID)
	return int(n), err
}
