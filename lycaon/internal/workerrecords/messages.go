package workerrecords

import (
	"cmp"
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/questionledgers"
	"github.com/lycaon/lycaon/pkg/api"
)

// MaxMessageBodyBytes, MaxPageMessages and MaxHistoryPageBytes bound stored
// framed messages and message pages by count and bytes.
const (
	MaxMessageBodyBytes = 8 * 1024
	MaxPageMessages     = 64
	MaxHistoryPageBytes = 16 * 1024
)

// MessageTooLargeError reports a message whose framed UTF-8 byte length exceeds Cap.
type MessageTooLargeError struct {
	Bytes int
	Cap   int
}

func (e *MessageTooLargeError) Error() string {
	return fmt.Sprintf("message is %d UTF-8 bytes, above the %d-byte limit", e.Bytes, e.Cap)
}

func (e *MessageTooLargeError) Unwrap() error { return ErrMessageTooLarge }

func checkMessageSize(m Message, workerName string) error {
	if n := FramedMessageBytes(m, workerName); n > MaxMessageBodyBytes {
		return &MessageTooLargeError{Bytes: n, Cap: MaxMessageBodyBytes}
	}
	return nil
}

// MessageKind says what a message does to its recipient.
type MessageKind string

const (
	// MessageInstruction directs the worker: it is delivered to it and can start a round.
	MessageInstruction MessageKind = "instruction"
	// MessageNote only informs. It starts no round and interrupts nothing.
	MessageNote MessageKind = "note"
)

// Message is one stored message.
type Message struct {
	ID            string               `json:"id"`
	WorkerID      string               `json:"worker_id"`
	Seq           int64                `json:"seq"`
	SenderRole    Role                 `json:"sender_role"`
	SenderID      string               `json:"sender_id"`
	RecipientRole Role                 `json:"recipient_role"`
	Kind          MessageKind          `json:"kind"`
	RoundOrdinal  int64                `json:"round_ordinal,omitempty"`
	Body          string               `json:"body,omitempty"`
	ArtifactRef   string               `json:"artifact_ref,omitempty"`
	ReplyTo       []int64              `json:"reply_to,omitempty"`
	NeedsReply    bool                 `json:"needs_reply"`
	ReplyState    api.WorkerReplyState `json:"reply_state,omitempty"`
	CreatedAt     string               `json:"created_at"`
}

func messageFromRow(m db.WorkerMessages) Message {
	return Message{
		ID: m.ID, WorkerID: m.WorkerID, Seq: m.Seq, SenderRole: Role(m.SenderRole), SenderID: m.SenderID,
		RecipientRole: Role(m.RecipientRole), Kind: MessageKind(m.Kind), RoundOrdinal: m.RoundOrdinal.Int64, Body: m.Body,
		ArtifactRef: m.ArtifactRef, NeedsReply: m.NeedsReply == 1, CreatedAt: m.CreatedAt,
	}
}

// MessageSpec is a message's content. Sender, recipient and originating
// round come from the caller's identity and the worker's state. When Goal is
// non-empty on a coordinator instruction, the worker's charter updates in the
// same transaction as the message.
type MessageSpec struct {
	// ID names the message when its sender's row already has one.
	ID          string  `json:"id,omitempty"`
	Body        string  `json:"body,omitempty"`
	ArtifactRef string  `json:"artifact_ref,omitempty"`
	ReplyTo     []int64 `json:"reply_to,omitempty"`
	NeedsReply  bool    `json:"needs_reply,omitempty"`
	Goal        string  `json:"goal,omitempty"`
	// Note makes a coordinator's message a note instead of an instruction. What
	// a worker sends is always one.
	Note bool `json:"note,omitempty"`
	// Observed is the round the sender last saw. When set, the send is refused
	// unless settlement alone led from it to the live round. It is a
	// precondition, not part of the message's identity.
	Observed *int64 `json:"-"`
}

// MessageReceipt names a stored message and the round it was recorded in.
type MessageReceipt struct {
	MessageID    string `json:"message_id"`
	AgentType    string `json:"agent_type"`
	WorkerID     string `json:"worker_id"`
	Seq          int64  `json:"seq"`
	RoundOrdinal int64  `json:"round_ordinal,omitempty"`
	JobID        string `json:"job_id,omitempty"`
}

// AppendMessage stores a message on a worker. The coordinator's session
// writes to the worker; the worker's child session writes to its coordinator,
// from its unsettled round.
func (s *Store) AppendMessage(ctx context.Context, actor Actor, op Op, workerID string, spec MessageSpec) (MessageReceipt, error) {
	spec.ArtifactRef = strings.TrimSpace(spec.ArtifactRef)
	spec.Goal = strings.TrimSpace(spec.Goal)
	if strings.TrimSpace(spec.Body) == "" && spec.ArtifactRef == "" {
		return MessageReceipt{}, ErrInvalidMessage
	}
	replyTargets, err := normalizeReplyTargets(spec.ReplyTo)
	if err != nil {
		return MessageReceipt{}, err
	}
	spec.ReplyTo = replyTargets
	return run(ctx, s, actor, op, "append_message", []any{workerID, spec}, func(q *db.Queries, tx *sql.Tx) (MessageReceipt, error) {
		w, sd, err := loadWorker(ctx, q, actor, workerID)
		if err != nil {
			return MessageReceipt{}, err
		}
		if sd == sideCoordinator {
			if _, err := workerFromRow(w); err != nil {
				return MessageReceipt{}, err
			}
		}
		if w.ClosedAt.Valid {
			return MessageReceipt{}, ErrWorkerClosed
		}
		kind := MessageInstruction
		if sd != sideCoordinator || spec.Note {
			kind = MessageNote
		}
		if spec.Goal != "" && kind != MessageInstruction {
			return MessageReceipt{}, ErrCoordinatorOnly
		}
		if err := checkObservedRound(ctx, q, w.ID, spec.Observed); err != nil {
			return MessageReceipt{}, err
		}
		// A message belongs to the round it was sent during. A coordinator
		// instructs a running round here; a stopped worker starts one with
		// AdmitRound instead. A note may follow a settled round and is about it.
		recipient := RoleWorker
		framedName := ""
		var round sql.NullInt64
		var jobID string
		r, err := q.GetUnsettledWorkerRound(ctx, w.ID)
		switch {
		case err == nil:
			round = sql.NullInt64{Int64: r.Ordinal, Valid: true}
			jobID = r.JobID
		case !db.IsNoRows(err):
			return MessageReceipt{}, err
		case kind == MessageInstruction:
			return MessageReceipt{}, ErrNoRunningRound
		default:
			r, err = q.GetLatestWorkerRound(ctx, w.ID)
			if db.IsNoRows(err) {
				return MessageReceipt{}, ErrNoRunningRound
			}
			if err != nil {
				return MessageReceipt{}, err
			}
		}
		if sd == sideWorker {
			recipient = RoleCoordinator
			framedName = w.Name
		}
		if err := checkMessageSize(Message{
			Seq: w.NextMessageSeq, Body: spec.Body, ArtifactRef: spec.ArtifactRef,
			ReplyTo: replyTargets, NeedsReply: spec.NeedsReply,
		}, framedName); err != nil {
			return MessageReceipt{}, err
		}
		if err := validateReplyTargets(ctx, q, w, sd, replyTargets); err != nil {
			return MessageReceipt{}, err
		}
		now := s.stamp()
		if spec.Goal != "" {
			if _, err := setCharterRow(ctx, q, now, actor, w.ID, api.WorkerTaskCharter{Goal: spec.Goal}); err != nil {
				return MessageReceipt{}, err
			}
		}
		seq, err := q.AllocateWorkerMessageSeq(ctx, db.AllocateWorkerMessageSeqParams{UpdatedAt: now, ID: w.ID})
		if err != nil {
			return MessageReceipt{}, err
		}
		id := cmp.Or(spec.ID, uuid.Must(uuid.NewV7()).String())
		needs := int64(0)
		if spec.NeedsReply {
			needs = 1
		}
		if err := q.InsertWorkerMessage(ctx, db.InsertWorkerMessageParams{
			ID: id, WorkerID: w.ID, Seq: seq, SenderRole: string(actor.Role), SenderID: actor.PrincipalID,
			RecipientRole: string(recipient), Kind: string(kind), RoundOrdinal: round, Body: spec.Body, ArtifactRef: spec.ArtifactRef,
			NeedsReply: needs, OperationID: op.ID, CreatedAt: now,
		}); err != nil {
			return MessageReceipt{}, err
		}
		if err := questionledgers.AppendEventTx(ctx, tx, questionledgers.EventInput{
			Kind:           "message",
			TaskID:         r.JobID,
			Round:          r.Ordinal,
			SourceRecordID: id,
		}); err != nil {
			return MessageReceipt{}, err
		}
		if err := recordMessageReplies(ctx, q, w, actor, seq, spec.NeedsReply, replyTargets, now); err != nil {
			return MessageReceipt{}, err
		}
		return MessageReceipt{MessageID: id, WorkerID: w.ID, Seq: seq, RoundOrdinal: round.Int64, AgentType: w.AgentType, JobID: jobID}, nil
	})
}

// MessageLabel is what stands before a delivered message: the worker's name if the recipient has several,
// its number, every message it answers, and whether it wants an answer.
func MessageLabel(workerName string, seq int64, replyTo []int64, needsReply bool) string {
	label := fmt.Sprintf("#%d", seq)
	if name := strings.TrimSpace(workerName); name != "" {
		label = name + " " + label
	}
	for i, target := range replyTo {
		if i == 0 {
			label += " (reply to "
		} else {
			label += ", "
		}
		label += fmt.Sprintf("#%d", target)
	}
	if len(replyTo) > 0 {
		label += ")"
	}
	if needsReply {
		label += " [needs reply]"
	}
	return label
}

// FramedMessageBytes returns the rendered byte length of m including its
// delivery framing: optional worker name prefix, sequence label, reply and
// needs-reply tags, body, and optional artifact reference.
func FramedMessageBytes(m Message, workerName string) int {
	n := len(MessageLabel(workerName, m.Seq, m.ReplyTo, m.NeedsReply)) + len(": ") + len(m.Body)
	if ref := strings.TrimSpace(m.ArtifactRef); ref != "" {
		if strings.TrimSpace(m.Body) != "" {
			n++
		}
		n += len("[artifact: ]") + len(ref)
	}
	return n
}

func messageByteLen(m Message) int {
	return len(m.Body) + len(m.ArtifactRef)
}

func listMessagesBefore(ctx context.Context, q *db.Queries, workerID string, beforeSeq int64, limit int) ([]Message, error) {
	rows, err := q.ListWorkerMessagesBefore(ctx, db.ListWorkerMessagesBeforeParams{
		WorkerID:  workerID,
		BeforeSeq: beforeSeq,
		PageLimit: int64(limit),
	})
	if err != nil {
		return nil, err
	}
	out := make([]Message, 0, len(rows))
	for _, m := range rows {
		out = append(out, messageFromRow(m))
	}
	if err := attachReplyMetadata(ctx, q, workerID, out); err != nil {
		return nil, err
	}
	return out, nil
}
