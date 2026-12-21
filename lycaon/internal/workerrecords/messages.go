package workerrecords

import (
	"context"
	"database/sql"
	"strings"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/db"
)

// MaxPageMessages and MaxHistoryPageBytes bound message pages by count and bytes.
const (
	MaxPageMessages     = 64
	MaxHistoryPageBytes = 16 * 1024
)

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
	ReplyToSeq    int64      `json:"reply_to_seq,omitempty"`
	ReplyTo       []int64    `json:"reply_to,omitempty"`
	NeedsReply    bool       `json:"needs_reply"`
	ReplyState    ReplyState `json:"reply_state,omitempty"`
	CreatedAt     string     `json:"created_at"`
}

func messageFromRow(m db.WorkerMessages) Message {
	return Message{
		ID: m.ID, WorkerID: m.WorkerID, Seq: m.Seq, SenderRole: Role(m.SenderRole), SenderID: m.SenderID,
		RecipientRole: Role(m.RecipientRole), RoundOrdinal: m.RoundOrdinal.Int64, Body: m.Body,
		ArtifactRef: m.ArtifactRef, ReplyToSeq: m.ReplyToSeq.Int64, NeedsReply: m.NeedsReply == 1, CreatedAt: m.CreatedAt,
	}
}

// MessageSpec is a message's content. Sender, recipient and originating
// round come from the caller's identity and the worker's state.
type MessageSpec struct {
	Body        string  `json:"body,omitempty"`
	ArtifactRef string  `json:"artifact_ref,omitempty"`
	ReplyToSeq  int64   `json:"reply_to_seq,omitempty"`
	ReplyTo     []int64 `json:"reply_to,omitempty"`
	NeedsReply  bool    `json:"needs_reply,omitempty"`
}

// MessageReceipt names a stored message.
type MessageReceipt struct {
	MessageID    string `json:"message_id"`
	WorkerID     string `json:"worker_id"`
	Seq          int64  `json:"seq"`
	RoundOrdinal int64  `json:"round_ordinal,omitempty"`
}

// AppendMessage stores a message on a worker. The coordinator's session
// writes to the worker; the worker's child session writes to its coordinator,
// from its unsettled round.
func (s *Store) AppendMessage(ctx context.Context, actor Actor, op Op, workerID string, spec MessageSpec) (MessageReceipt, error) {
	spec.ArtifactRef = strings.TrimSpace(spec.ArtifactRef)
	if strings.TrimSpace(spec.Body) == "" && spec.ArtifactRef == "" {
		return MessageReceipt{}, ErrInvalidMessage
	}
	replyTargets, err := normalizeReplyTargets(spec.ReplyToSeq, spec.ReplyTo)
	if err != nil {
		return MessageReceipt{}, err
	}
	spec.ReplyToSeq = firstReplySeq(replyTargets)
	spec.ReplyTo = replyTargets
	return run(ctx, s, actor, op, "append_message", []any{workerID, spec}, func(q *db.Queries, _ *sql.Tx) (MessageReceipt, error) {
		w, sd, err := loadWorker(ctx, q, actor, workerID)
		if err != nil {
			return MessageReceipt{}, err
		}
		if w.ClosedAt.Valid {
			return MessageReceipt{}, ErrWorkerClosed
		}
		// Every message belongs to the round it was sent during. A coordinator
		// instructs a running round here; a stopped worker starts one with
		// StartRound instead.
		recipient := RoleWorker
		var round sql.NullInt64
		r, err := q.GetUnsettledWorkerRound(ctx, w.ID)
		switch {
		case err == nil:
			round = sql.NullInt64{Int64: r.Ordinal, Valid: true}
		case !db.IsNoRows(err):
			return MessageReceipt{}, err
		case sd == sideCoordinator:
			return MessageReceipt{}, ErrNoRunningRound
		}
		if sd == sideWorker {
			recipient = RoleCoordinator
		}
		if err := validateReplyTargets(ctx, q, w, sd, replyTargets); err != nil {
			return MessageReceipt{}, err
		}
		now := s.stamp()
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
		if err := recordMessageReplies(ctx, q, w, actor, seq, spec.NeedsReply, replyTargets, now); err != nil {
			return MessageReceipt{}, err
		}
		return MessageReceipt{MessageID: id, WorkerID: w.ID, Seq: seq, RoundOrdinal: round.Int64}, nil
	})
}

// MessageRef identifies one stored message on a worker.
type MessageRef struct {
	WorkerID string `json:"worker_id"`
	Seq      int64  `json:"seq"`
}

// ReadSource records how a message's complete body reached its recipient's model.
type ReadSource string

const (
	ReadSourcePresented ReadSource = "presented"
	ReadSourceQuery     ReadSource = "query"
)

func (r ReadSource) valid() bool {
	return r == ReadSourcePresented || r == ReadSourceQuery
}

// BlockReason records why a message could not be shown whole to its recipient.
type BlockReason string

const (
	BlockReasonScreened BlockReason = "screened"
)

func (b BlockReason) valid() bool {
	return b == BlockReasonScreened
}

// MessageRead is one recorded read fact for a message by its recipient session.
type MessageRead struct {
	WorkerID        string     `json:"worker_id"`
	Seq             int64      `json:"seq"`
	ReaderSessionID string     `json:"reader_session_id"`
	ReadAt          string     `json:"read_at"`
	Source          ReadSource `json:"source"`
	Ref             string     `json:"ref,omitempty"`
}

// MessageBlock is one recorded block fact for a message that could not be shown
// whole to its recipient session.
type MessageBlock struct {
	WorkerID        string      `json:"worker_id"`
	Seq             int64       `json:"seq"`
	ReaderSessionID string      `json:"reader_session_id"`
	Reason          BlockReason `json:"reason"`
	At              string      `json:"at"`
}

// OutstandingPage is a bounded slice of outstanding messages for one recipient.
type OutstandingPage struct {
	Messages []Message `json:"messages"`
	More     bool      `json:"more,omitempty"`
}

// OutstandingOptions bounds an outstanding-message lookup.
type OutstandingOptions struct {
	Limit                int
	MaxBytes             int
	ExcludeRoundOpenings bool
}

// ListOutstanding lists outstanding messages addressed to the actor's side
// within a count cap and a hard byte bound. A message is outstanding when it is
// addressed to the recipient, has no read row for the actor's session, and has
// no block for the actor's session.
func (s *Store) ListOutstanding(ctx context.Context, actor Actor, workerID string, opts OutstandingOptions) (OutstandingPage, error) {
	if err := actor.check(); err != nil {
		return OutstandingPage{}, err
	}
	maxBytes := opts.MaxBytes
	if maxBytes <= 0 {
		maxBytes = MaxHistoryPageBytes
	}
	countCap := min(max(opts.Limit, 1), MaxPageMessages)
	w, sd, err := loadWorker(ctx, s.q, actor, workerID)
	if err != nil {
		return OutstandingPage{}, err
	}
	recipient := RoleWorker
	if sd == sideCoordinator {
		recipient = RoleCoordinator
	}
	var round sql.NullInt64
	excludeOpenings := int64(0)
	if recipient == RoleWorker {
		r, err := s.q.GetUnsettledWorkerRound(ctx, w.ID)
		if db.IsNoRows(err) {
			return OutstandingPage{}, nil
		}
		if err != nil {
			return OutstandingPage{}, err
		}
		round = sql.NullInt64{Int64: r.Ordinal, Valid: true}
		if opts.ExcludeRoundOpenings {
			excludeOpenings = 1
		}
	}
	rows, err := s.q.ListOutstandingWorkerMessages(ctx, db.ListOutstandingWorkerMessagesParams{
		WorkerID:        w.ID,
		RecipientRole:   string(recipient),
		RoundOrdinal:    round,
		ExcludeOpenings: excludeOpenings,
		ReaderSessionID: actor.SessionID,
		PageLimit:       int64(countCap + 1),
	})
	if err != nil {
		return OutstandingPage{}, err
	}
	if len(rows) == 0 {
		return OutstandingPage{}, nil
	}
	var page OutstandingPage
	usedBytes := 0
	for i, row := range rows {
		if i >= countCap {
			page.More = true
			break
		}
		m := messageFromRow(row)
		msgBytes := messageByteLen(m)
		if usedBytes+msgBytes > maxBytes {
			page.More = true
			break
		}
		page.Messages = append(page.Messages, m)
		usedBytes += msgBytes
	}
	return page, nil
}

func messageByteLen(m Message) int {
	return len(m.Body) + len(m.ArtifactRef)
}

// RecordReads records read facts for an exact set of message identities using
// the actor's session and host time. Every message must exist and be addressed
// to the actor's side; the first read stands and repeats are no-ops. Returns
// the number of newly written read rows.
func (s *Store) RecordReads(ctx context.Context, actor Actor, refs []MessageRef, source ReadSource, ref string) (int, error) {
	if err := actor.check(); err != nil {
		return 0, err
	}
	if !source.valid() {
		return 0, ErrInvalidRead
	}
	if len(refs) == 0 {
		return 0, nil
	}
	ref = strings.TrimSpace(ref)
	tx, err := s.handle.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	q := s.q.WithTx(tx)
	now := s.stamp()
	type workerSide struct {
		w  db.Workers
		sd side
	}
	workers := make(map[string]workerSide, 1)
	seen := make(map[MessageRef]struct{}, len(refs))
	inserted := 0
	for _, item := range refs {
		workerID := strings.TrimSpace(item.WorkerID)
		if workerID == "" || item.Seq <= 0 {
			return 0, ErrInvalidRead
		}
		key := MessageRef{WorkerID: workerID, Seq: item.Seq}
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		ws, ok := workers[workerID]
		if !ok {
			w, sd, err := loadWorker(ctx, q, actor, workerID)
			if err != nil {
				return 0, err
			}
			ws = workerSide{w: w, sd: sd}
			workers[workerID] = ws
		}
		expected := RoleWorker
		if ws.sd == sideCoordinator {
			expected = RoleCoordinator
		}
		msg, err := q.GetWorkerMessageBySeq(ctx, db.GetWorkerMessageBySeqParams{WorkerID: ws.w.ID, Seq: item.Seq})
		if db.IsNoRows(err) {
			return 0, ErrMessageNotFound
		}
		if err != nil {
			return 0, err
		}
		if msg.RecipientRole != string(expected) {
			return 0, ErrNotRecipient
		}
		n, err := q.InsertWorkerMessageRead(ctx, db.InsertWorkerMessageReadParams{
			WorkerID:        ws.w.ID,
			Seq:             item.Seq,
			ReaderSessionID: actor.SessionID,
			ReadAt:          now,
			Source:          string(source),
			Ref:             ref,
		})
		if err != nil {
			return 0, err
		}
		inserted += int(n)
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return inserted, nil
}

// RecordBlock records that a message could not be shown whole to the actor's
// session. The message must exist and be addressed to the actor's side.
func (s *Store) RecordBlock(ctx context.Context, actor Actor, workerID string, seq int64, reason BlockReason) error {
	if err := actor.check(); err != nil {
		return err
	}
	if seq <= 0 || !reason.valid() {
		return ErrInvalidBlock
	}
	tx, err := s.handle.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	q := s.q.WithTx(tx)
	w, sd, err := loadWorker(ctx, q, actor, workerID)
	if err != nil {
		return err
	}
	expected := RoleWorker
	if sd == sideCoordinator {
		expected = RoleCoordinator
	}
	msg, err := q.GetWorkerMessageBySeq(ctx, db.GetWorkerMessageBySeqParams{WorkerID: w.ID, Seq: seq})
	if db.IsNoRows(err) {
		return ErrMessageNotFound
	}
	if err != nil {
		return err
	}
	if msg.RecipientRole != string(expected) {
		return ErrNotRecipient
	}
	if _, err := q.InsertWorkerMessageBlock(ctx, db.InsertWorkerMessageBlockParams{
		WorkerID:        w.ID,
		Seq:             seq,
		ReaderSessionID: actor.SessionID,
		Reason:          string(reason),
		At:              s.stamp(),
	}); err != nil {
		return err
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
	if err := attachReplyMetadata(ctx, s.q, w.ID, out); err != nil {
		return nil, err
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
		msgBytes := messageByteLen(m)
		if len(out) > 0 && usedBytes+msgBytes > maxBytes {
			break
		}
		out = append(out, m)
		usedBytes += msgBytes
	}
	if err := attachReplyMetadata(ctx, s.q, w.ID, out); err != nil {
		return nil, 0, err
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
		SessionID: actor.SessionID, ReaderSessionID: actor.SessionID,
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
	readerSessionID := ""
	if w.ChildSessionID.Valid {
		readerSessionID = w.ChildSessionID.String
	}
	rows, err := s.q.ListUnappliedRoundInstructions(ctx, db.ListUnappliedRoundInstructionsParams{
		WorkerID: w.ID, RoundOrdinal: sql.NullInt64{Int64: ordinal, Valid: true}, ReaderSessionID: readerSessionID,
	})
	if err != nil {
		return nil, err
	}
	out := make([]Message, 0, len(rows))
	for _, m := range rows {
		out = append(out, messageFromRow(m))
	}
	if err := attachReplyMetadata(ctx, s.q, w.ID, out); err != nil {
		return nil, err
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
		WorkerID: w.ID, ReaderSessionID: actor.SessionID,
	})
	return int(n), err
}

// MessageReads returns recorded reads for a worker's messages by readerSessionID,
// keyed by message sequence number.
func (s *Store) MessageReads(ctx context.Context, actor Actor, workerID, readerSessionID string) (map[int64]MessageRead, error) {
	if err := actor.check(); err != nil {
		return nil, err
	}
	w, _, err := loadWorker(ctx, s.q, actor, workerID)
	if err != nil {
		return nil, err
	}
	readerSessionID = strings.TrimSpace(readerSessionID)
	if readerSessionID == "" {
		return map[int64]MessageRead{}, nil
	}
	rows, err := s.q.ListWorkerMessageReadsByReader(ctx, db.ListWorkerMessageReadsByReaderParams{
		WorkerID: w.ID, ReaderSessionID: readerSessionID,
	})
	if err != nil {
		return nil, err
	}
	out := make(map[int64]MessageRead, len(rows))
	for _, r := range rows {
		out[r.Seq] = MessageRead{
			WorkerID:        r.WorkerID,
			Seq:             r.Seq,
			ReaderSessionID: r.ReaderSessionID,
			ReadAt:          r.ReadAt,
			Source:          ReadSource(r.Source),
			Ref:             r.Ref,
		}
	}
	return out, nil
}

// MessageBlocks returns recorded blocks for a worker's messages by
// readerSessionID, keyed by message sequence number.
func (s *Store) MessageBlocks(ctx context.Context, actor Actor, workerID, readerSessionID string) (map[int64]MessageBlock, error) {
	if err := actor.check(); err != nil {
		return nil, err
	}
	w, _, err := loadWorker(ctx, s.q, actor, workerID)
	if err != nil {
		return nil, err
	}
	readerSessionID = strings.TrimSpace(readerSessionID)
	if readerSessionID == "" {
		return map[int64]MessageBlock{}, nil
	}
	rows, err := s.q.ListWorkerMessageBlocksByReader(ctx, db.ListWorkerMessageBlocksByReaderParams{
		WorkerID: w.ID, ReaderSessionID: readerSessionID,
	})
	if err != nil {
		return nil, err
	}
	out := make(map[int64]MessageBlock, len(rows))
	for _, r := range rows {
		out[r.Seq] = MessageBlock{
			WorkerID:        r.WorkerID,
			Seq:             r.Seq,
			ReaderSessionID: r.ReaderSessionID,
			Reason:          BlockReason(r.Reason),
			At:              r.At,
		}
	}
	return out, nil
}

// LatestRoundOpenings returns the latest round whose opening set carried each
// instruction sequence on workerID.
func (s *Store) LatestRoundOpenings(ctx context.Context, actor Actor, workerID string) (map[int64]int64, error) {
	if err := actor.check(); err != nil {
		return nil, err
	}
	w, _, err := loadWorker(ctx, s.q, actor, workerID)
	if err != nil {
		return nil, err
	}
	rows, err := s.q.ListWorkerLatestRoundOpenings(ctx, w.ID)
	if err != nil {
		return nil, err
	}
	out := make(map[int64]int64, len(rows))
	for _, r := range rows {
		out[r.Seq] = r.OpenedRound
	}
	return out, nil
}

// MessageHistoryRevision returns a host-owned revision for workerID's message
// history that advances on every message arrival, read, block, round opening,
// and reply-state transition.
func (s *Store) MessageHistoryRevision(ctx context.Context, actor Actor, workerID string) (int64, error) {
	if err := actor.check(); err != nil {
		return 0, err
	}
	w, _, err := loadWorker(ctx, s.q, actor, workerID)
	if err != nil {
		return 0, err
	}
	return s.q.GetWorkerMessageHistoryRevision(ctx, w.ID)
}
