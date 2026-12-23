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
	}
}

// MessageSpec is a message's content. Sender, recipient and originating
// round come from the caller's identity and the worker's state. When Goal is
// non-empty on a coordinator instruction, the worker's charter updates in the
// same transaction as the message.
type MessageSpec struct {
	Body        string  `json:"body,omitempty"`
	ArtifactRef string  `json:"artifact_ref,omitempty"`
	ReplyTo     []int64 `json:"reply_to,omitempty"`
	NeedsReply  bool    `json:"needs_reply,omitempty"`
	Goal        string  `json:"goal,omitempty"`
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
		if err := checkObservedRound(ctx, q, w.ID, spec.Observed); err != nil {
			return MessageReceipt{}, err
		}
		// Every message belongs to the round it was sent during. A coordinator
		// instructs a running round here; a stopped worker starts one with
		// AdmitRound instead.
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
		case sd == sideCoordinator:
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
		id := uuid.Must(uuid.NewV7()).String()
		needs := int64(0)
		if spec.NeedsReply {
			needs = 1
		}
		if err := q.InsertWorkerMessage(ctx, db.InsertWorkerMessageParams{
			ID: id, WorkerID: w.ID, Seq: seq, SenderRole: string(actor.Role), SenderID: actor.PrincipalID,
			RecipientRole: string(recipient), RoundOrdinal: round, Body: spec.Body, ArtifactRef: spec.ArtifactRef,
			NeedsReply: needs, OperationID: op.ID, CreatedAt: now,
		}); err != nil {
			return MessageReceipt{}, err
		}
		if err := recordMessageReplies(ctx, q, w, actor, seq, spec.NeedsReply, replyTargets, now); err != nil {
			return MessageReceipt{}, err
		}
		return MessageReceipt{MessageID: id, WorkerID: w.ID, Seq: seq, RoundOrdinal: round.Int64, JobID: jobID}, nil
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
// within a count cap and a hard framed byte bound. A message is outstanding
// when it is addressed to the recipient, has no read row for the actor's
// session, and has no block for the actor's session.
func (s *Store) ListOutstanding(ctx context.Context, actor Actor, workerID string, opts OutstandingOptions) (OutstandingPage, error) {
	if err := actor.check(); err != nil {
		return OutstandingPage{}, err
	}
	w, sd, err := loadWorker(ctx, s.q, actor, workerID)
	if err != nil {
		return OutstandingPage{}, err
	}
	recipient := RoleWorker
	framedName := ""
	if sd == sideCoordinator {
		recipient = RoleCoordinator
		framedName = w.Name
	}
	var round sql.NullInt64
	excludeOpenings := false
	if recipient == RoleWorker && opts.ExcludeRoundOpenings {
		r, err := s.q.GetUnsettledWorkerRound(ctx, w.ID)
		if db.IsNoRows(err) {
			return OutstandingPage{}, nil
		}
		if err != nil {
			return OutstandingPage{}, err
		}
		round = sql.NullInt64{Int64: r.Ordinal, Valid: true}
		excludeOpenings = true
	}
	return listOutstandingWithQueries(ctx, s.q, w.ID, recipient, framedName, actor.SessionID, 0, round, excludeOpenings, opts.Limit, opts.MaxBytes)
}

// ListOutstandingWorkerInstructionsTx lists a worker's outstanding coordinator
// instructions inside a caller-owned transaction using the single definition
// of outstanding messages.
func (s *Store) ListOutstandingWorkerInstructionsTx(ctx context.Context, tx *sql.Tx, workerID string, limit, maxBytes int) (OutstandingPage, error) {
	return s.ListOutstandingWorkerInstructionsAfterTx(ctx, tx, workerID, 0, limit, maxBytes)
}

// ListOutstandingWorkerInstructionsAfterTx lists a worker's outstanding
// coordinator instructions with sequence strictly greater than afterSeq inside
// a caller-owned transaction using the single definition of outstanding messages.
func (s *Store) ListOutstandingWorkerInstructionsAfterTx(ctx context.Context, tx *sql.Tx, workerID string, afterSeq int64, limit, maxBytes int) (OutstandingPage, error) {
	q := s.q.WithTx(tx)
	w, err := q.GetWorker(ctx, strings.TrimSpace(workerID))
	if db.IsNoRows(err) {
		return OutstandingPage{}, ErrWorkerNotFound
	}
	if err != nil {
		return OutstandingPage{}, err
	}
	return listOutstandingWithQueries(ctx, q, w.ID, RoleWorker, "", w.ChildSessionID.String, afterSeq, sql.NullInt64{}, false, limit, maxBytes)
}

func listOutstandingWithQueries(
	ctx context.Context,
	q *db.Queries,
	workerID string,
	recipient Role,
	framedName string,
	readerSessionID string,
	afterSeq int64,
	round sql.NullInt64,
	excludeOpenings bool,
	limit, maxBytes int,
) (OutstandingPage, error) {
	if maxBytes <= 0 {
		maxBytes = MaxHistoryPageBytes
	}
	countCap := min(max(limit, 1), MaxPageMessages)
	excludeFlag := int64(0)
	if excludeOpenings {
		excludeFlag = 1
	}
	rows, err := q.ListOutstandingWorkerMessages(ctx, db.ListOutstandingWorkerMessagesParams{
		WorkerID:        workerID,
		RecipientRole:   string(recipient),
		AfterSeq:        afterSeq,
		RoundOrdinal:    round,
		ExcludeOpenings: excludeFlag,
		ReaderSessionID: readerSessionID,
		PageLimit:       int64(countCap + 1),
	})
	if err != nil {
		return OutstandingPage{}, err
	}
	if len(rows) == 0 {
		return OutstandingPage{}, nil
	}
	// Reply links are part of a message's framed size, so they load first.
	candidates := make([]Message, 0, len(rows))
	for _, row := range rows {
		candidates = append(candidates, messageFromRow(row))
	}
	if err := attachReplyMetadata(ctx, q, workerID, candidates); err != nil {
		return OutstandingPage{}, err
	}
	var page OutstandingPage
	usedBytes := 0
	for i, m := range candidates {
		if i >= countCap {
			page.More = true
			break
		}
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
	return page, nil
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
	candidates := make([]Message, 0, len(rows))
	for _, row := range rows {
		candidates = append(candidates, messageFromRow(row))
	}
	if err := attachReplyMetadata(ctx, s.q, w.ID, candidates); err != nil {
		return nil, 0, err
	}
	out := make([]Message, 0, min(len(rows), limit))
	usedBytes := 0
	for i, m := range candidates {
		if i >= limit {
			break
		}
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
