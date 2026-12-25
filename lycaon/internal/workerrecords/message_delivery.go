package workerrecords

import (
	"context"
	"database/sql"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/timelayout"
)

// Messages answers what each side of a worker has been shown: the messages
// still outstanding for a session, the reads and blocks recorded for it, the
// reply requests still open, and the stored history. Sending stays with Store,
// because a message takes its round and sequence from the worker's state.
type Messages struct {
	handle db.Handle
	q      *db.Queries
	now    func() time.Time
}

func (m *Messages) stamp() string { return timelayout.Format(m.now()) }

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
// session, and has no block for the actor's session. For a worker's running
// round, the round's stop border (message_seq) and messages are read in one
// snapshot so a stopped round never sees messages sent after its stop.
func (m *Messages) ListOutstanding(ctx context.Context, actor Actor, workerID string, opts OutstandingOptions) (OutstandingPage, error) {
	if err := actor.check(); err != nil {
		return OutstandingPage{}, err
	}
	tx, err := m.handle.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return OutstandingPage{}, err
	}
	defer func() { _ = tx.Rollback() }()
	q := m.q.WithTx(tx)
	w, sd, err := loadWorker(ctx, q, actor, workerID)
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
	var maxSeq sql.NullInt64
	excludeOpenings := false
	if recipient == RoleWorker && opts.ExcludeRoundOpenings {
		r, err := q.GetUnsettledWorkerRound(ctx, w.ID)
		if db.IsNoRows(err) {
			return OutstandingPage{}, nil
		}
		if err != nil {
			return OutstandingPage{}, err
		}
		round = sql.NullInt64{Int64: r.Ordinal, Valid: true}
		excludeOpenings = true
		stop, err := ReadJobStop(ctx, q, r.JobID)
		if err != nil {
			return OutstandingPage{}, err
		}
		if stop != nil {
			maxSeq = sql.NullInt64{Int64: stop.MessageSeq, Valid: true}
		}
	}
	return listOutstandingWithQueries(ctx, q, w.ID, recipient, framedName, actor.SessionID, 0, maxSeq, round, excludeOpenings, opts.Limit, opts.MaxBytes)
}

// ListOutstandingWorkerInstructionsTx lists a worker's outstanding coordinator
// instructions inside a caller-owned transaction using the single definition
// of outstanding messages.
func (m *Messages) ListOutstandingWorkerInstructionsTx(ctx context.Context, tx *sql.Tx, workerID string, limit, maxBytes int) (OutstandingPage, error) {
	return m.ListOutstandingWorkerInstructionsAfterTx(ctx, tx, workerID, 0, limit, maxBytes)
}

// ListOutstandingWorkerInstructionsAfterTx lists a worker's outstanding
// coordinator instructions with sequence strictly greater than afterSeq inside
// a caller-owned transaction using the single definition of outstanding messages.
func (m *Messages) ListOutstandingWorkerInstructionsAfterTx(ctx context.Context, tx *sql.Tx, workerID string, afterSeq int64, limit, maxBytes int) (OutstandingPage, error) {
	q := m.q.WithTx(tx)
	w, err := q.GetWorker(ctx, strings.TrimSpace(workerID))
	if db.IsNoRows(err) {
		return OutstandingPage{}, ErrWorkerNotFound
	}
	if err != nil {
		return OutstandingPage{}, err
	}
	return listOutstandingWithQueries(ctx, q, w.ID, RoleWorker, "", w.ChildSessionID.String, afterSeq, sql.NullInt64{}, sql.NullInt64{}, false, limit, maxBytes)
}

func listOutstandingWithQueries(
	ctx context.Context,
	q *db.Queries,
	workerID string,
	recipient Role,
	framedName string,
	readerSessionID string,
	afterSeq int64,
	maxSeq sql.NullInt64,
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
		MaxSeq:          maxSeq,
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
	for i, msg := range candidates {
		if i >= countCap {
			page.More = true
			break
		}
		msgBytes := FramedMessageBytes(msg, framedName)
		if len(page.Messages) > 0 {
			msgBytes++ // "\n" separator between lines
		}
		if usedBytes+msgBytes > maxBytes {
			page.More = true
			break
		}
		page.Messages = append(page.Messages, msg)
		usedBytes += msgBytes
	}
	return page, nil
}

// RecordReads records read facts for an exact set of message identities using
// the actor's session and host time. Every message must exist and be addressed
// to the actor's side; the first read stands and repeats are no-ops. Returns
// the number of newly written read rows.
func (m *Messages) RecordReads(ctx context.Context, actor Actor, refs []MessageRef, source ReadSource, ref string) (int, error) {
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
	tx, err := m.handle.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	q := m.q.WithTx(tx)
	now := m.stamp()
	type workerSide struct {
		w    db.Workers
		sd   side
		stop *JobStop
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
			var stop *JobStop
			if sd == sideWorker {
				r, rErr := q.GetUnsettledWorkerRound(ctx, w.ID)
				if rErr != nil && !db.IsNoRows(rErr) {
					return 0, rErr
				}
				if rErr == nil {
					stop, err = ReadJobStop(ctx, q, r.JobID)
					if err != nil {
						return 0, err
					}
				}
			}
			ws = workerSide{w: w, sd: sd, stop: stop}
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
		// A stopped round never marks messages sent after its stop border read;
		// they stay outstanding for the next round.
		if ws.sd == sideWorker && ws.stop != nil && item.Seq > ws.stop.MessageSeq {
			continue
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
func (m *Messages) RecordBlock(ctx context.Context, actor Actor, workerID string, seq int64, reason BlockReason) error {
	if err := actor.check(); err != nil {
		return err
	}
	if seq <= 0 || !reason.valid() {
		return ErrInvalidBlock
	}
	tx, err := m.handle.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	q := m.q.WithTx(tx)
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
		At:              m.stamp(),
	}); err != nil {
		return err
	}
	return tx.Commit()
}

// History reads a worker's messages before a sequence, newest first. Reading
// history never changes what counts as delivered.
func (m *Messages) History(ctx context.Context, actor Actor, workerID string, beforeSeq int64, limit int) ([]Message, error) {
	if err := actor.check(); err != nil {
		return nil, err
	}
	w, _, err := loadWorker(ctx, m.q, actor, workerID)
	if err != nil {
		return nil, err
	}
	if limit <= 0 || limit > MaxPageMessages {
		limit = MaxPageMessages
	}
	if beforeSeq <= 0 {
		beforeSeq = w.NextMessageSeq
	}
	rows, err := m.q.ListWorkerMessagesBefore(ctx, db.ListWorkerMessagesBeforeParams{WorkerID: w.ID, BeforeSeq: beforeSeq, PageLimit: int64(limit)})
	if err != nil {
		return nil, err
	}
	out := make([]Message, 0, len(rows))
	for _, row := range rows {
		out = append(out, messageFromRow(row))
	}
	if err := attachReplyMetadata(ctx, m.q, w.ID, out); err != nil {
		return nil, err
	}
	return out, nil
}

// HistoryBounded reads up to limit messages before beforeSeq within maxBytes,
// newest first, returning nextBefore > 0 when older messages remain. Reading
// history never changes delivery cursors.
func (m *Messages) HistoryBounded(ctx context.Context, actor Actor, workerID string, beforeSeq int64, limit, maxBytes int) ([]Message, int64, error) {
	if err := actor.check(); err != nil {
		return nil, 0, err
	}
	w, _, err := loadWorker(ctx, m.q, actor, workerID)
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
	rows, err := m.q.ListWorkerMessagesBefore(ctx, db.ListWorkerMessagesBeforeParams{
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
	if err := attachReplyMetadata(ctx, m.q, w.ID, candidates); err != nil {
		return nil, 0, err
	}
	out := make([]Message, 0, min(len(rows), limit))
	usedBytes := 0
	for i, msg := range candidates {
		if i >= limit {
			break
		}
		msgBytes := FramedMessageBytes(msg, "")
		if len(out) > 0 {
			msgBytes++
		}
		if usedBytes+msgBytes > maxBytes {
			break
		}
		out = append(out, msg)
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
func (m *Messages) PendingCoordinatorMessageWorkers(ctx context.Context, actor Actor) ([]PendingMessageWorker, error) {
	if err := actor.check(); err != nil {
		return nil, err
	}
	if actor.Role != RoleCoordinator {
		return nil, ErrCoordinatorOnly
	}
	rows, err := m.q.ListPendingCoordinatorMessageWorkers(ctx, db.ListPendingCoordinatorMessageWorkersParams{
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
func (m *Messages) UnreadCoordinatorCount(ctx context.Context, actor Actor, workerID string) (int, error) {
	if err := actor.check(); err != nil {
		return 0, err
	}
	w, err := coordinatorWorkerAnyState(ctx, m.q, actor, workerID)
	if err != nil {
		return 0, err
	}
	n, err := m.q.CountUnreadCoordinatorWorkerMessages(ctx, db.CountUnreadCoordinatorWorkerMessagesParams{
		WorkerID: w.ID, ReaderSessionID: actor.SessionID,
	})
	return int(n), err
}

// Reads returns recorded reads for a worker's messages by readerSessionID,
// keyed by message sequence number.
func (m *Messages) Reads(ctx context.Context, actor Actor, workerID, readerSessionID string) (map[int64]MessageRead, error) {
	if err := actor.check(); err != nil {
		return nil, err
	}
	w, _, err := loadWorker(ctx, m.q, actor, workerID)
	if err != nil {
		return nil, err
	}
	readerSessionID = strings.TrimSpace(readerSessionID)
	if readerSessionID == "" {
		return map[int64]MessageRead{}, nil
	}
	rows, err := m.q.ListWorkerMessageReadsByReader(ctx, db.ListWorkerMessageReadsByReaderParams{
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

// Blocks returns recorded blocks for a worker's messages by
// readerSessionID, keyed by message sequence number.
func (m *Messages) Blocks(ctx context.Context, actor Actor, workerID, readerSessionID string) (map[int64]MessageBlock, error) {
	if err := actor.check(); err != nil {
		return nil, err
	}
	w, _, err := loadWorker(ctx, m.q, actor, workerID)
	if err != nil {
		return nil, err
	}
	readerSessionID = strings.TrimSpace(readerSessionID)
	if readerSessionID == "" {
		return map[int64]MessageBlock{}, nil
	}
	rows, err := m.q.ListWorkerMessageBlocksByReader(ctx, db.ListWorkerMessageBlocksByReaderParams{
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
func (m *Messages) LatestRoundOpenings(ctx context.Context, actor Actor, workerID string) (map[int64]int64, error) {
	if err := actor.check(); err != nil {
		return nil, err
	}
	w, _, err := loadWorker(ctx, m.q, actor, workerID)
	if err != nil {
		return nil, err
	}
	rows, err := m.q.ListWorkerLatestRoundOpenings(ctx, w.ID)
	if err != nil {
		return nil, err
	}
	out := make(map[int64]int64, len(rows))
	for _, r := range rows {
		out[r.Seq] = r.OpenedRound
	}
	return out, nil
}

// HistoryRevision returns a host-owned revision for workerID's message
// history that advances on every message arrival, read, block, round opening,
// and reply-state transition.
func (m *Messages) HistoryRevision(ctx context.Context, actor Actor, workerID string) (int64, error) {
	if err := actor.check(); err != nil {
		return 0, err
	}
	w, _, err := loadWorker(ctx, m.q, actor, workerID)
	if err != nil {
		return 0, err
	}
	return m.q.GetWorkerMessageHistoryRevision(ctx, w.ID)
}
