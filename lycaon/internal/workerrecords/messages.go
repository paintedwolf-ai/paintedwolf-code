package workerrecords

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/db"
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
	ID            string `json:"id"`
	WorkerID      string `json:"worker_id"`
	Seq           int64  `json:"seq"`
	SenderRole    Role   `json:"sender_role"`
	SenderID      string `json:"sender_id"`
	RecipientRole Role   `json:"recipient_role"`
	RoundOrdinal  int64  `json:"round_ordinal,omitempty"`
	Body          string `json:"body,omitempty"`
	ArtifactRef   string `json:"artifact_ref,omitempty"`
	ReplyToSeq    int64  `json:"reply_to_seq,omitempty"`
	NeedsReply    bool   `json:"needs_reply"`
	CreatedAt     string `json:"created_at"`
}

func messageFromRow(m db.WorkerMessages) Message {
	return Message{
		ID: m.ID, WorkerID: m.WorkerID, Seq: m.Seq, SenderRole: Role(m.SenderRole), SenderID: m.SenderID,
		RecipientRole: Role(m.RecipientRole), RoundOrdinal: m.RoundOrdinal.Int64, Body: m.Body,
		ArtifactRef: m.ArtifactRef, ReplyToSeq: m.ReplyToSeq.Int64, NeedsReply: m.NeedsReply == 1, CreatedAt: m.CreatedAt,
	}
}

// MessageSpec is a message's content. Sender, recipient and originating
// round come from the caller's identity and the worker's state. A non-empty
// Goal updates the worker's standing brief in the same transaction.
type MessageSpec struct {
	Body        string `json:"body,omitempty"`
	ArtifactRef string `json:"artifact_ref,omitempty"`
	ReplyToSeq  int64  `json:"reply_to_seq,omitempty"`
	NeedsReply  bool   `json:"needs_reply,omitempty"`
	Goal        string `json:"goal,omitempty"`
}

// MessageReceipt names a stored message.
type MessageReceipt struct {
	MessageID    string `json:"message_id"`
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
	return run(ctx, s, actor, op, "append_message", []any{workerID, spec}, func(q *db.Queries, _ *sql.Tx) (MessageReceipt, error) {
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
		// Every message belongs to the round it was sent during. A coordinator
		// instructs a running round here; a stopped worker starts one with
		// StartRound instead.
		recipient := RoleWorker
		framedName := ""
		var round sql.NullInt64
		roundJobID := ""
		r, err := q.GetUnsettledWorkerRound(ctx, w.ID)
		switch {
		case err == nil:
			round = sql.NullInt64{Int64: r.Ordinal, Valid: true}
			roundJobID = r.JobID
		case !db.IsNoRows(err):
			return MessageReceipt{}, err
		case sd == sideCoordinator:
			return MessageReceipt{}, ErrNoRunningRound
		}
		if sd == sideWorker {
			recipient = RoleCoordinator
			framedName = w.Name
		}
		if err := checkMessageSize(Message{
			Seq: w.NextMessageSeq, Body: spec.Body, ArtifactRef: spec.ArtifactRef,
			ReplyToSeq: spec.ReplyToSeq, NeedsReply: spec.NeedsReply,
		}, framedName); err != nil {
			return MessageReceipt{}, err
		}
		if spec.ReplyToSeq != 0 {
			if spec.ReplyToSeq < 0 || spec.ReplyToSeq >= w.NextMessageSeq {
				return MessageReceipt{}, ErrReplyUnknown
			}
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
		id := uuid.Must(uuid.NewV7()).String()
		needs := int64(0)
		if spec.NeedsReply {
			needs = 1
		}
		if err := q.InsertWorkerMessage(ctx, db.InsertWorkerMessageParams{
			ID: id, WorkerID: w.ID, Seq: seq, SenderRole: string(actor.Role), SenderID: actor.PrincipalID,
			RecipientRole: string(recipient), RoundOrdinal: round, Body: spec.Body, ArtifactRef: spec.ArtifactRef,
			ReplyToSeq: nullInt(spec.ReplyToSeq), NeedsReply: needs, OperationID: op.ID, CreatedAt: now,
		}); err != nil {
			return MessageReceipt{}, err
		}
		return MessageReceipt{MessageID: id, WorkerID: w.ID, Seq: seq, RoundOrdinal: round.Int64, JobID: roundJobID}, nil
	})
}

// Page is the outstanding delivery page for one recipient session.
type Page struct {
	ID       string    `json:"id"`
	Messages []Message `json:"messages"`
	More     bool      `json:"more,omitempty"`
}

// OpenPageBounded opens or replays an undelivered page strictly bounded by
// message count and framed byte budget, never exceeding maxBytes.
func (s *Store) OpenPageBounded(ctx context.Context, actor Actor, workerID string, generation int64, limit, maxBytes int) (Page, error) {
	if err := actor.check(); err != nil {
		return Page{}, err
	}
	if generation < 0 {
		return Page{}, ErrPageStale
	}
	if maxBytes <= 0 {
		maxBytes = MaxHistoryPageBytes
	}
	countCap := min(max(limit, 1), MaxPageMessages)
	tx, err := s.handle.BeginTx(ctx, nil)
	if err != nil {
		return Page{}, err
	}
	defer func() { _ = tx.Rollback() }()
	q := s.q.WithTx(tx)
	w, sd, err := loadWorker(ctx, q, actor, workerID)
	if err != nil {
		return Page{}, err
	}
	recipient := RoleWorker
	if sd == sideCoordinator {
		recipient = RoleCoordinator
	}
	// A worker reads only its running round's instructions after those the
	// round started with, which reached it in the round's prompt. One that
	// missed its round stays undelivered and is reported as not applied.
	var round sql.NullInt64
	after := int64(0)
	if recipient == RoleWorker {
		r, err := q.GetUnsettledWorkerRound(ctx, w.ID)
		if db.IsNoRows(err) {
			return Page{}, nil
		}
		if err != nil {
			return Page{}, err
		}
		round, after = sql.NullInt64{Int64: r.Ordinal, Valid: true}, r.InstructionLastSeq.Int64
	}
	key := db.GetWorkerMessageDeliveryParams{WorkerID: w.ID, RecipientSessionID: actor.SessionID, Generation: generation}
	state, err := q.GetWorkerMessageDelivery(ctx, key)
	if err != nil && !db.IsNoRows(err) {
		return Page{}, err
	}
	// A coordinator's compaction starts a generation without replaying what
	// it was already shown; a worker's round instructions are shown again.
	if db.IsNoRows(err) && recipient == RoleCoordinator {
		if state.DeliveredThroughSeq, err = q.GetWorkerMessageDeliveredThrough(ctx, db.GetWorkerMessageDeliveredThroughParams{WorkerID: w.ID, RecipientSessionID: actor.SessionID}); err != nil {
			return Page{}, err
		}
	}
	if err == nil && state.PageID != "" {
		msgs, more, err := pageMessages(ctx, q, w.ID, recipient, round, state.PageFirstSeq.Int64-1, state.PageLastSeq.Int64)
		if err != nil {
			return Page{}, err
		}
		return Page{ID: state.PageID, Messages: msgs, More: more}, tx.Commit()
	}
	rows, err := q.ListWorkerMessagesAfter(ctx, db.ListWorkerMessagesAfterParams{
		WorkerID: w.ID, AfterSeq: max(state.DeliveredThroughSeq, after), RecipientRole: string(recipient),
		RoundOrdinal: round, PageLimit: int64(countCap + 1),
	})
	if err != nil {
		return Page{}, err
	}
	if len(rows) == 0 {
		return Page{}, nil
	}
	framedName := ""
	if recipient == RoleCoordinator {
		framedName = w.Name
	}
	page := Page{ID: uuid.Must(uuid.NewV7()).String()}
	usedBytes := 0
	for i, row := range rows {
		if i >= countCap {
			page.More = true
			break
		}
		m := messageFromRow(row)
		msgBytes := FramedMessageBytes(m, framedName)
		if len(page.Messages) > 0 {
			msgBytes++ // "\n" separator between lines
		}
		if usedBytes+msgBytes > maxBytes {
			page.More = true
			break
		}
		page.Messages = append(page.Messages, m)
		usedBytes += msgBytes
	}
	if len(page.Messages) == 0 {
		return Page{More: true}, nil
	}
	lastSeq := page.Messages[len(page.Messages)-1].Seq
	if _, err := q.OpenWorkerMessagePage(ctx, db.OpenWorkerMessagePageParams{
		WorkerID: w.ID, RecipientSessionID: actor.SessionID, Generation: generation, PageID: page.ID,
		PageFirstSeq: nullInt(rows[0].Seq), PageLastSeq: nullInt(lastSeq), UpdatedAt: s.stamp(),
	}); err != nil {
		return Page{}, err
	}
	return page, tx.Commit()
}

func pageMessages(ctx context.Context, q *db.Queries, workerID string, recipient Role, round sql.NullInt64, after, last int64) ([]Message, bool, error) {
	rows, err := q.ListWorkerMessagesAfter(ctx, db.ListWorkerMessagesAfterParams{
		WorkerID: workerID, AfterSeq: after, RecipientRole: string(recipient), RoundOrdinal: round, PageLimit: MaxPageMessages + 1,
	})
	if err != nil {
		return nil, false, err
	}
	var out []Message
	more := false
	for _, m := range rows {
		if m.Seq > last {
			more = true
			break
		}
		out = append(out, messageFromRow(m))
	}
	return out, more, nil
}

// FramedMessageBytes returns the rendered byte length of m including its
// delivery framing: optional worker name prefix, sequence label, reply and
// needs-reply tags, body, and optional artifact reference.
func FramedMessageBytes(m Message, workerName string) int {
	n := 1 + len(strconv.FormatInt(m.Seq, 10))
	if name := strings.TrimSpace(workerName); name != "" {
		n += len(name) + 1
	}
	if m.ReplyToSeq > 0 {
		n += len(" (reply to #)") + len(strconv.FormatInt(m.ReplyToSeq, 10))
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

// CommitPage records that a response including the page succeeded.
// Committing a page already committed is a no-op; any other page is stale.
func (s *Store) CommitPage(ctx context.Context, actor Actor, workerID string, generation int64, pageID string) error {
	if err := actor.check(); err != nil {
		return err
	}
	tx, err := s.handle.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	q := s.q.WithTx(tx)
	w, _, err := loadWorker(ctx, q, actor, workerID)
	if err != nil {
		return err
	}
	n, err := q.CommitWorkerMessagePage(ctx, db.CommitWorkerMessagePageParams{
		UpdatedAt: s.stamp(), WorkerID: w.ID, RecipientSessionID: actor.SessionID, Generation: generation, PageID: strings.TrimSpace(pageID),
	})
	if err != nil {
		return err
	}
	if n == 0 {
		state, err := q.GetWorkerMessageDelivery(ctx, db.GetWorkerMessageDeliveryParams{WorkerID: w.ID, RecipientSessionID: actor.SessionID, Generation: generation})
		if err != nil && !db.IsNoRows(err) {
			return err
		}
		if err != nil || state.PageID != "" {
			return ErrPageStale
		}
		return tx.Commit()
	}
	return tx.Commit()
}

// History reads a worker's messages before a sequence, newest first. Reading
// history never changes what counts as delivered.
func (s *Store) History(ctx context.Context, actor Actor, workerID string, beforeSeq int64, limit int) ([]Message, error) {
	if err := actor.check(); err != nil {
		return nil, err
	}
	w, _, err := loadWorker(ctx, s.q, actor, workerID)
	if err != nil {
		return nil, err
	}
	if limit <= 0 || limit > MaxPageMessages {
		limit = MaxPageMessages
	}
	if beforeSeq <= 0 {
		beforeSeq = w.NextMessageSeq
	}
	rows, err := s.q.ListWorkerMessagesBefore(ctx, db.ListWorkerMessagesBeforeParams{WorkerID: w.ID, BeforeSeq: beforeSeq, PageLimit: int64(limit)})
	if err != nil {
		return nil, err
	}
	out := make([]Message, 0, len(rows))
	for _, m := range rows {
		out = append(out, messageFromRow(m))
	}
	return out, nil
}

// HistoryBounded reads up to limit messages before beforeSeq within maxBytes,
// newest first, returning nextBefore > 0 when older messages remain. Reading
// history never changes delivery cursors.
func (s *Store) HistoryBounded(ctx context.Context, actor Actor, workerID string, beforeSeq int64, limit, maxBytes int) ([]Message, int64, error) {
	if err := actor.check(); err != nil {
		return nil, 0, err
	}
	w, _, err := loadWorker(ctx, s.q, actor, workerID)
	if err != nil {
		return nil, 0, err
	}
	if limit <= 0 || limit >= MaxPageMessages {
		limit = MaxPageMessages - 1
	}
	if maxBytes <= 0 {
		maxBytes = MaxHistoryPageBytes
	}
	if beforeSeq <= 0 {
		beforeSeq = w.NextMessageSeq
	}
	rows, err := s.q.ListWorkerMessagesBefore(ctx, db.ListWorkerMessagesBeforeParams{
		WorkerID: w.ID, BeforeSeq: beforeSeq, PageLimit: int64(limit + 1),
	})
	if err != nil {
		return nil, 0, err
	}
	if len(rows) == 0 {
		return nil, 0, nil
	}
	out := make([]Message, 0, min(len(rows), limit))
	usedBytes := 0
	for i, row := range rows {
		if i >= limit {
			break
		}
		m := messageFromRow(row)
		msgBytes := FramedMessageBytes(m, "")
		if len(out) > 0 {
			msgBytes++
		}
		if usedBytes+msgBytes > maxBytes {
			break
		}
		out = append(out, m)
		usedBytes += msgBytes
	}
	var nextBefore int64
	if len(rows) > len(out) && len(out) > 0 {
		nextBefore = out[len(out)-1].Seq
	}
	return out, nextBefore, nil
}

// PendingMessageWorker names a worker with undelivered coordinator messages.
type PendingMessageWorker struct {
	ID   string
	Name string
}

// PendingCoordinatorMessageWorkers lists the session's workers that have
// undelivered messages addressed to the coordinator, ordered by oldest unread
// message timestamp so multi-worker paging never starves quieter workers.
func (s *Store) PendingCoordinatorMessageWorkers(ctx context.Context, actor Actor) ([]PendingMessageWorker, error) {
	if err := actor.check(); err != nil {
		return nil, err
	}
	if actor.Role != RoleCoordinator {
		return nil, ErrCoordinatorOnly
	}
	rows, err := s.q.ListPendingCoordinatorMessageWorkers(ctx, db.ListPendingCoordinatorMessageWorkersParams{
		SessionID: actor.SessionID, RecipientSessionID: actor.SessionID,
	})
	if err != nil {
		return nil, err
	}
	out := make([]PendingMessageWorker, 0, len(rows))
	for _, r := range rows {
		out = append(out, PendingMessageWorker{ID: r.ID, Name: r.Name})
	}
	return out, nil
}

// NotApplied lists the instructions queued for a round that its worker never
// received before the round ended. They start nothing; the coordinator sees
// them with the round's result and decides whether to send them again.
func (s *Store) NotApplied(ctx context.Context, actor Actor, workerID string, ordinal int64) ([]Message, error) {
	if err := actor.check(); err != nil {
		return nil, err
	}
	w, err := coordinatorWorkerAnyState(ctx, s.q, actor, workerID)
	if err != nil {
		return nil, err
	}
	r, err := s.q.GetWorkerRound(ctx, db.GetWorkerRoundParams{WorkerID: w.ID, Ordinal: ordinal})
	if db.IsNoRows(err) {
		return nil, ErrRoundNotFound
	}
	if err != nil {
		return nil, err
	}
	if !r.SettledAt.Valid {
		return nil, nil
	}
	delivered := int64(0)
	if w.ChildSessionID.Valid {
		if delivered, err = s.q.GetWorkerDeliveredThrough(ctx, db.GetWorkerDeliveredThroughParams{WorkerID: w.ID, RecipientSessionID: w.ChildSessionID.String}); err != nil {
			return nil, err
		}
	}
	rows, err := s.q.ListRoundInstructionsAfter(ctx, db.ListRoundInstructionsAfterParams{
		WorkerID: w.ID, RoundOrdinal: sql.NullInt64{Int64: ordinal, Valid: true}, AfterSeq: max(delivered, r.InstructionLastSeq.Int64),
	})
	if err != nil {
		return nil, err
	}
	out := make([]Message, 0, len(rows))
	for _, m := range rows {
		out = append(out, messageFromRow(m))
	}
	return out, nil
}

// UnreadCoordinatorCount counts messages sent to the coordinator that have not
// been delivered in a coordinator request yet.
func (s *Store) UnreadCoordinatorCount(ctx context.Context, actor Actor, workerID string) (int, error) {
	if err := actor.check(); err != nil {
		return 0, err
	}
	w, err := coordinatorWorkerAnyState(ctx, s.q, actor, workerID)
	if err != nil {
		return 0, err
	}
	n, err := s.q.CountUnreadCoordinatorWorkerMessages(ctx, db.CountUnreadCoordinatorWorkerMessagesParams{
		WorkerID: w.ID, RecipientSessionID: actor.SessionID,
	})
	return int(n), err
}

// DeliveredThrough reports the highest message sequence delivered to recipientSessionID.
func (s *Store) DeliveredThrough(ctx context.Context, actor Actor, workerID, recipientSessionID string) (int64, error) {
	if err := actor.check(); err != nil {
		return 0, err
	}
	w, _, err := loadWorker(ctx, s.q, actor, workerID)
	if err != nil {
		return 0, err
	}
	recipientSessionID = strings.TrimSpace(recipientSessionID)
	if recipientSessionID == "" {
		return 0, nil
	}
	return s.q.GetWorkerDeliveredThrough(ctx, db.GetWorkerDeliveredThroughParams{
		WorkerID: w.ID, RecipientSessionID: recipientSessionID,
	})
}
