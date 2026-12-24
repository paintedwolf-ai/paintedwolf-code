package workerrecords

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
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

// Message is one stored message.
type Message struct {
	ID            string     `json:"id"`
	WorkerID      string     `json:"worker_id"`
	Seq           int64      `json:"seq"`
	SenderRole    Role       `json:"sender_role"`
	SenderID      string     `json:"sender_id"`
	RecipientRole Role       `json:"recipient_role"`
	RoundOrdinal  int64      `json:"round_ordinal,omitempty"`
	Body          string     `json:"body,omitempty"`
	ArtifactRef   string     `json:"artifact_ref,omitempty"`
	ReplyTo       []int64    `json:"reply_to,omitempty"`
	NeedsReply    bool       `json:"needs_reply"`
	ReplyState    ReplyState `json:"reply_state,omitempty"`
	CreatedAt     string     `json:"created_at"`
	// Kind tells an instruction, which directs the worker, from a note.
	Kind api.WorkerMessageKind `json:"kind"`
}

// ReplyTarget is the message a delivered line names as the one it answers, or
// zero. Further targets are recorded but not shown on the line.
func (m Message) ReplyTarget() int64 {
	if len(m.ReplyTo) == 0 {
		return 0
	}
	return m.ReplyTo[0]
}

func messageFromRow(m db.WorkerMessages) Message {
	return Message{
		ID: m.ID, WorkerID: m.WorkerID, Seq: m.Seq, SenderRole: Role(m.SenderRole), SenderID: m.SenderID,
		RecipientRole: Role(m.RecipientRole), RoundOrdinal: m.RoundOrdinal.Int64, Body: m.Body,
		ArtifactRef: m.ArtifactRef, NeedsReply: m.NeedsReply == 1, CreatedAt: m.CreatedAt,
		Kind: api.WorkerMessageKind(m.Kind),
	}
}

// MessageSpec is a message's content. Sender, recipient and originating
// round come from the caller's identity and the worker's state. When Goal is
// non-empty on a coordinator instruction, the worker's charter updates in the
// same transaction as the message.
type MessageSpec struct {
	// ID is the message's identity when its caller already gave it one.
	ID          string  `json:"id,omitempty"`
	Body        string  `json:"body,omitempty"`
	ArtifactRef string  `json:"artifact_ref,omitempty"`
	ReplyTo     []int64 `json:"reply_to,omitempty"`
	NeedsReply  bool    `json:"needs_reply,omitempty"`
	Goal        string  `json:"goal,omitempty"`
	// Note sends a coordinator's message as information. It directs nothing, so
	// it needs no running round and carries no goal and no reply request. What a
	// worker sends is always a note.
	Note bool `json:"note,omitempty"`
	// Observed is the round the sender last saw. When set, the send is refused
	// unless settlement alone led from it to the live round. It is a
	// precondition, not part of the message's identity.
	Observed *int64 `json:"-"`
}

// MessageReceipt names a stored message and the round it was recorded in.
type MessageReceipt struct {
	MessageID    string `json:"message_id"`
	WorkerID     string `json:"worker_id"`
	Seq          int64  `json:"seq"`
	RoundOrdinal int64  `json:"round_ordinal,omitempty"`
	JobID        string `json:"job_id,omitempty"`
}

// AppendMessage stores a message on a worker. The coordinator's session
// writes to the worker, an instruction only while a round runs and a note
// whenever the worker is open. The worker's child session writes notes to its
// coordinator.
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
		if w.ClosedAt.Valid {
			return MessageReceipt{}, ErrWorkerClosed
		}
		if spec.Goal != "" && sd != sideCoordinator {
			return MessageReceipt{}, ErrCoordinatorOnly
		}
		kind := api.WorkerMessageKindNote
		if sd == sideCoordinator {
			if spec.Note && (spec.Goal != "" || spec.NeedsReply) {
				return MessageReceipt{}, ErrInvalidMessage
			}
			if !spec.Note {
				kind = api.WorkerMessageKindInstruction
			}
		}
		if err := checkObservedRound(ctx, q, w.ID, spec.Observed); err != nil {
			return MessageReceipt{}, err
		}
		// A message belongs to the round it was sent during, if one ran. A
		// coordinator instructs a running round here; a stopped worker starts one
		// with AdmitRound instead.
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
		case kind == api.WorkerMessageKindInstruction:
			return MessageReceipt{}, ErrNoRunningRound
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
			charterJSON, err := encodeCharter(api.WorkerTaskCharter{Goal: spec.Goal})
			if err != nil {
				return MessageReceipt{}, err
			}
			if _, err := q.UpdateWorkerProfile(ctx, db.UpdateWorkerProfileParams{
				AgentType: w.AgentType, ScopeMode: w.ScopeMode, CharterJson: charterJSON, UpdatedAt: now, ID: w.ID,
			}); err != nil {
				return MessageReceipt{}, err
			}
		}
		seq, err := q.AllocateWorkerMessageSeq(ctx, db.AllocateWorkerMessageSeqParams{UpdatedAt: now, ID: w.ID})
		if err != nil {
			return MessageReceipt{}, err
		}
		id := spec.ID
		if id == "" {
			id = uuid.Must(uuid.NewV7()).String()
		}
		needs := int64(0)
		if spec.NeedsReply {
			needs = 1
		}
		if err := q.InsertWorkerMessage(ctx, db.InsertWorkerMessageParams{
			ID: id, WorkerID: w.ID, Seq: seq, SenderRole: string(actor.Role), SenderID: actor.PrincipalID,
			RecipientRole: string(recipient), RoundOrdinal: round, Body: spec.Body, ArtifactRef: spec.ArtifactRef,
			NeedsReply: needs, OperationID: op.ID, CreatedAt: now, Kind: string(kind),
		}); err != nil {
			return MessageReceipt{}, err
		}
		if round.Valid && jobID != "" {
			if _, err := questionledgers.AppendEventTx(ctx, tx, questionledgers.EventInput{
				Kind:           "message",
				TaskID:         jobID,
				Round:          round.Int64,
				SourceRecordID: id,
			}); err != nil {
				return MessageReceipt{}, err
			}
		}
		if err := recordMessageReplies(ctx, q, w, actor, seq, spec.NeedsReply, replyTargets, now); err != nil {
			return MessageReceipt{}, err
		}
		return MessageReceipt{MessageID: id, WorkerID: w.ID, Seq: seq, RoundOrdinal: round.Int64, JobID: jobID}, nil
	})
}

// FramedMessageBytes returns the rendered byte length of m including its
// delivery framing: optional worker name prefix, sequence label, reply and
// needs-reply tags, body, and optional artifact reference.
func FramedMessageBytes(m Message, workerName string) int {
	n := 1 + len(strconv.FormatInt(m.Seq, 10))
	if name := strings.TrimSpace(workerName); name != "" {
		n += len(name) + 1
	}
	if target := m.ReplyTarget(); target > 0 {
		n += len(" (reply to #)") + len(strconv.FormatInt(target, 10))
	}
	if m.NeedsReply {
		n += len(" [needs reply]")
	}
	n += len(": ") + len(m.Body)
	if ref := strings.TrimSpace(m.ArtifactRef); ref != "" {
		if strings.TrimSpace(m.Body) != "" {
			n++
		}
		n += len("[artifact: ]") + len(ref)
	}
	return n
}
