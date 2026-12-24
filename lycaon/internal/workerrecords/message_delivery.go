package workerrecords

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/workcount"
	"github.com/lycaon/lycaon/pkg/api"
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

// BlockReason records why a message could not be shown whole to its recipient.
type BlockReason string

const (
	BlockReasonScreened BlockReason = "screened"
)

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
func (m *Messages) ListOutstanding(ctx context.Context, actor Actor, workerID string, opts OutstandingOptions) (OutstandingPage, error) {
	if err := actor.check(); err != nil {
		return OutstandingPage{}, err
	}
	w, sd, err := loadWorker(ctx, m.q, actor, workerID)
	if err != nil {
		return OutstandingPage{}, err
	}
	want := outstandingQuery{workerID: w.ID, recipient: sd.recipient(), readerSessionID: actor.SessionID}
	if sd == sideCoordinator {
		want.framedName = w.Name
	}
	if sd == sideWorker && opts.ExcludeRoundOpenings {
		r, err := m.q.GetUnsettledWorkerRound(ctx, w.ID)
		if db.IsNoRows(err) {
			return OutstandingPage{}, nil
		}
		if err != nil {
			return OutstandingPage{}, err
		}
		want.beyondOpeningsOf = r.Ordinal
	}
	return listOutstandingWithQueries(ctx, m.q, want, opts.Limit, opts.MaxBytes)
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
	return listOutstandingWithQueries(ctx, q, instructionsOf(w, afterSeq), limit, maxBytes)
}

// outstandingQuery selects one recipient's outstanding messages on a worker.
type outstandingQuery struct {
	workerID        string
	recipient       Role
	readerSessionID string
	// framedName is the worker name that each message is shown with, if any.
	framedName string
	afterSeq   int64
	// instructionsOnly leaves out notes.
	instructionsOnly bool
	// beyondOpeningsOf leaves out what that round opened with; zero leaves out
	// nothing.
	beyondOpeningsOf int64
}

// instructionsOf selects what still directs w, which a note never does.
func instructionsOf(w db.Workers, afterSeq int64) outstandingQuery {
	return outstandingQuery{
		workerID: w.ID, recipient: RoleWorker, readerSessionID: w.ChildSessionID.String, afterSeq: afterSeq, instructionsOnly: true,
	}
}

func listOutstandingWithQueries(ctx context.Context, q *db.Queries, want outstandingQuery, limit, maxBytes int) (OutstandingPage, error) {
	if maxBytes <= 0 {
		maxBytes = MaxHistoryPageBytes
	}
	countCap := min(max(limit, 1), MaxPageMessages)
	flag := func(set bool) int64 {
		if set {
			return 1
		}
		return 0
	}
	rows, err := q.ListOutstandingWorkerMessages(ctx, db.ListOutstandingWorkerMessagesParams{
		WorkerID:         want.workerID,
		RecipientRole:    string(want.recipient),
		InstructionsOnly: flag(want.instructionsOnly),
		AfterSeq:         want.afterSeq,
		RoundOrdinal:     nullInt(want.beyondOpeningsOf),
		ExcludeOpenings:  flag(want.beyondOpeningsOf != 0),
		ReaderSessionID:  want.readerSessionID,
		PageLimit:        int64(countCap + 1),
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
	if err := attachReplyMetadata(ctx, q, want.workerID, candidates); err != nil {
		return OutstandingPage{}, err
	}
	var page OutstandingPage
	usedBytes := 0
	for i, msg := range candidates {
		if i >= countCap {
			page.More = true
			break
		}
		msgBytes := FramedMessageBytes(msg, want.framedName)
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

// MessageOutcomes are the messages one answered request settled for its
// recipient. A message it shows and also queried counts as shown.
type MessageOutcomes struct {
	Presented []MessageRef
	Queried   []MessageRef
	Screened  []MessageRef
}

var messageReadWrites = workcount.For("worker_message_reads")

// RecordOutcomes writes one answered request's reads and blocks in one
// transaction and returns the number of newly written read rows. Every message
// must exist and be addressed to the actor's side; the first read stands,
// repeats are no-ops, and a message this request reads takes no block.
func (m *Messages) RecordOutcomes(ctx context.Context, actor Actor, outcomes MessageOutcomes, ref string) (int, error) {
	if err := actor.check(); err != nil {
		return 0, err
	}
	if len(outcomes.Presented)+len(outcomes.Queried)+len(outcomes.Screened) == 0 {
		return 0, nil
	}
	tx, err := m.handle.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	w := outcomeWriter{q: m.q.WithTx(tx), actor: actor, now: m.stamp(), ref: strings.TrimSpace(ref), workers: map[string]outcomeWorker{}}
	written := map[ReadSource]int64{}
	settled := map[MessageRef]bool{}
	total := 0
	for _, reads := range []struct {
		source ReadSource
		refs   []MessageRef
	}{{ReadSourcePresented, outcomes.Presented}, {ReadSourceQuery, outcomes.Queried}} {
		for _, item := range reads.refs {
			n, err := w.read(ctx, item, reads.source)
			if err != nil {
				return 0, err
			}
			settled[item] = true
			written[reads.source] += n
			total += int(n)
		}
	}
	for _, item := range outcomes.Screened {
		if settled[item] {
			continue
		}
		if err := w.block(ctx, item); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	for source, n := range written {
		messageReadWrites.Add(string(source), n)
	}
	return total, nil
}

type outcomeWorker struct {
	w  db.Workers
	sd side
}

type outcomeWriter struct {
	q        *db.Queries
	actor    Actor
	now, ref string
	workers  map[string]outcomeWorker
}

// received returns the worker of a message addressed to the actor's side.
func (o *outcomeWriter) received(ctx context.Context, item MessageRef) (db.Workers, error) {
	ws, ok := o.workers[item.WorkerID]
	if !ok {
		w, sd, err := loadWorker(ctx, o.q, o.actor, item.WorkerID)
		if err != nil {
			return db.Workers{}, err
		}
		ws = outcomeWorker{w: w, sd: sd}
		o.workers[item.WorkerID] = ws
	}
	msg, err := o.q.GetWorkerMessageBySeq(ctx, db.GetWorkerMessageBySeqParams{WorkerID: ws.w.ID, Seq: item.Seq})
	if db.IsNoRows(err) {
		return db.Workers{}, ErrMessageNotFound
	}
	if err != nil {
		return db.Workers{}, err
	}
	if msg.RecipientRole != string(ws.sd.recipient()) {
		return db.Workers{}, ErrNotRecipient
	}
	return ws.w, nil
}

func (o *outcomeWriter) read(ctx context.Context, item MessageRef, source ReadSource) (int64, error) {
	w, err := o.received(ctx, item)
	if err != nil {
		return 0, err
	}
	return o.q.InsertWorkerMessageRead(ctx, db.InsertWorkerMessageReadParams{
		WorkerID: w.ID, Seq: item.Seq, ReaderSessionID: o.actor.SessionID, ReadAt: o.now, Source: string(source), Ref: o.ref,
	})
}

func (o *outcomeWriter) block(ctx context.Context, item MessageRef) error {
	w, err := o.received(ctx, item)
	if err != nil {
		return err
	}
	_, err = o.q.InsertWorkerMessageBlock(ctx, db.InsertWorkerMessageBlockParams{
		WorkerID: w.ID, Seq: item.Seq, ReaderSessionID: o.actor.SessionID, Reason: string(BlockReasonScreened), At: o.now,
	})
	return err
}

// NotRead keeps the messages that the actor reads by query and has yet to read:
// those addressed to its side, without a worker's instructions, which reach it
// in its rounds. A blocked message stays, because a later read supersedes
// its block; messages of workers the actor cannot see are dropped.
func (m *Messages) NotRead(ctx context.Context, actor Actor, refs []MessageRef) ([]MessageRef, error) {
	if err := actor.check(); err != nil {
		return nil, err
	}
	states := map[string]map[int64]MessageState{}
	sides := map[string]side{}
	var out []MessageRef
	for _, item := range refs {
		if _, loaded := states[item.WorkerID]; !loaded {
			w, sd, err := loadWorker(ctx, m.q, actor, item.WorkerID)
			if errors.Is(err, ErrWorkerNotFound) {
				states[item.WorkerID] = nil
				continue
			}
			if err != nil {
				return nil, err
			}
			if states[item.WorkerID], err = m.MessageStates(ctx, actor, w.ID); err != nil {
				return nil, err
			}
			sides[item.WorkerID] = sd
		}
		state, known := states[item.WorkerID][item.Seq]
		if !known || state.Recipient != sides[item.WorkerID].recipient() || state.Read == ReadStateRead {
			continue
		}
		stored, err := m.q.GetWorkerMessageBySeq(ctx, db.GetWorkerMessageBySeqParams{WorkerID: item.WorkerID, Seq: item.Seq})
		if err != nil {
			return nil, err
		}
		if stored.Kind == string(api.WorkerMessageKindNote) {
			out = append(out, item)
		}
	}
	return out, nil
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

// CoordinatorStatus is what a coordinator is told about its workers' messages:
// how many it has not read, and which workers wait for its answer.
type CoordinatorStatus struct {
	UnreadMessages int64
	UnreadWorkers  int64
	// AwaitingReply names the waiting workers, longest wait first.
	AwaitingReply []string
}

// CoordinatorStatus reads the session's message status in one snapshot.
func (m *Messages) CoordinatorStatus(ctx context.Context, actor Actor) (CoordinatorStatus, error) {
	if err := actor.check(); err != nil {
		return CoordinatorStatus{}, err
	}
	if actor.Role != RoleCoordinator {
		return CoordinatorStatus{}, ErrCoordinatorOnly
	}
	tx, err := m.handle.BeginTx(ctx, nil)
	if err != nil {
		return CoordinatorStatus{}, err
	}
	defer func() { _ = tx.Rollback() }()
	q := m.q.WithTx(tx)
	unread, err := q.CountCoordinatorUnreadMessages(ctx, db.CountCoordinatorUnreadMessagesParams{
		SessionID: actor.SessionID, ReaderSessionID: actor.SessionID,
	})
	if err != nil {
		return CoordinatorStatus{}, err
	}
	waiting, err := q.ListWorkersAwaitingReply(ctx, actor.SessionID)
	if err != nil {
		return CoordinatorStatus{}, err
	}
	return CoordinatorStatus{UnreadMessages: unread.Messages, UnreadWorkers: unread.Workers, AwaitingReply: waiting}, nil
}

// PlacedInstruction is one instruction a running round's conversation holds
// beside its opening set.
type PlacedInstruction struct {
	Message
	// Shown reports that an answered request carried it, whole or screened.
	Shown bool
}

// InstructionsToPlace lists the instructions the running round of the actor's
// worker keeps in its conversation, in the order they were sent. A worker with
// no running round has none.
func (m *Messages) InstructionsToPlace(ctx context.Context, actor Actor) (round int64, out []PlacedInstruction, err error) {
	if err := actor.check(); err != nil {
		return 0, nil, err
	}
	w, err := m.q.GetWorkerByChildSession(ctx, db.NullString(actor.SessionID))
	if db.IsNoRows(err) {
		return 0, nil, nil
	}
	if err != nil {
		return 0, nil, err
	}
	current, err := m.q.GetUnsettledWorkerRound(ctx, w.ID)
	if db.IsNoRows(err) {
		return 0, nil, nil
	}
	if err != nil {
		return 0, nil, err
	}
	rows, err := m.q.ListWorkerInstructionsToPlace(ctx, db.ListWorkerInstructionsToPlaceParams{
		WorkerID: w.ID, RoundOrdinal: current.Ordinal, ReaderSessionID: actor.SessionID,
	})
	if err != nil || len(rows) == 0 {
		return current.Ordinal, nil, err
	}
	messages := make([]Message, 0, len(rows))
	for _, r := range rows {
		messages = append(messages, messageFromRow(db.WorkerMessages{
			ID: r.ID, WorkerID: r.WorkerID, Seq: r.Seq, SenderRole: r.SenderRole, SenderID: r.SenderID,
			RecipientRole: r.RecipientRole, RoundOrdinal: r.RoundOrdinal, Body: r.Body, ArtifactRef: r.ArtifactRef,
			NeedsReply: r.NeedsReply, OperationID: r.OperationID, CreatedAt: r.CreatedAt, Kind: r.Kind,
		}))
	}
	if err := attachReplyMetadata(ctx, m.q, w.ID, messages); err != nil {
		return 0, nil, err
	}
	for i, message := range messages {
		out = append(out, PlacedInstruction{Message: message, Shown: rows[i].WasShown != 0})
	}
	return current.Ordinal, out, nil
}

// UnreadNotes counts the notes the actor's worker session has yet to read.
func (m *Messages) UnreadNotes(ctx context.Context, actor Actor) (int64, error) {
	if err := actor.check(); err != nil {
		return 0, err
	}
	return m.q.CountUnreadWorkerNotes(ctx, db.NullString(actor.SessionID))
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
