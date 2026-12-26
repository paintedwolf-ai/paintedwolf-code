package workerrecords

import (
	"context"
	"database/sql"
	"math"

	"github.com/lycaon/lycaon/internal/db"
)

// ReadState is what a message's recipient has been shown of it.
type ReadState string

const (
	ReadStateUnread  ReadState = "unread"
	ReadStateRead    ReadState = "read"
	ReadStateBlocked ReadState = "blocked"
)

// MessageState is one message's standing with its recipient. Sender and
// recipient see the same state.
type MessageState struct {
	Recipient Role
	Read      ReadState
	// ReadAt is when the recipient read it; empty until then.
	ReadAt string
	// OpenedRound is the latest round whose opening set holds the message;
	// zero when none does.
	OpenedRound int64
}

// MessageStates returns the standing of every message on workerID, keyed by
// sequence. A message is unread exactly while it is outstanding for its
// recipient.
func (m *Messages) MessageStates(ctx context.Context, actor Actor, workerID string) (map[int64]MessageState, error) {
	if err := actor.check(); err != nil {
		return nil, err
	}
	tx, err := beginReadTx(ctx, m.handle)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	q := m.q.WithTx(tx)
	w, _, err := loadWorker(ctx, q, actor, workerID)
	if err != nil {
		return nil, err
	}
	return messageStatesWithQueries(ctx, q, w)
}

func messageStatesWithQueries(ctx context.Context, q *db.Queries, w db.Workers) (map[int64]MessageState, error) {
	openings, err := latestRoundOpeningsWithQueries(ctx, q, w.ID)
	if err != nil {
		return nil, err
	}
	out := map[int64]MessageState{}
	add := func(recipient Role, seq int64, state ReadState, readAt string) {
		out[seq] = MessageState{Recipient: recipient, Read: state, ReadAt: readAt, OpenedRound: openings[seq]}
	}
	for _, reader := range []struct {
		role      Role
		sessionID string
	}{{RoleCoordinator, w.SessionID}, {RoleWorker, w.ChildSessionID.String}} {
		seqs, err := outstandingSeqs(ctx, q, w.ID, reader.role, reader.sessionID)
		if err != nil {
			return nil, err
		}
		reads, err := readsWithQueries(ctx, q, w.ID, reader.sessionID)
		if err != nil {
			return nil, err
		}
		blocks, err := blocksWithQueries(ctx, q, w.ID, reader.sessionID)
		if err != nil {
			return nil, err
		}
		for _, seq := range seqs {
			add(reader.role, seq, ReadStateUnread, "")
		}
		for seq := range blocks {
			add(reader.role, seq, ReadStateBlocked, "")
		}
		// A read supersedes an earlier block.
		for seq, read := range reads {
			add(reader.role, seq, ReadStateRead, read.ReadAt)
		}
	}
	return out, nil
}

func outstandingSeqs(ctx context.Context, q *db.Queries, workerID string, recipient Role, readerSessionID string) ([]int64, error) {
	var seqs []int64
	for after := int64(0); ; after = seqs[len(seqs)-1] {
		page, err := listOutstandingWithQueries(ctx, q, workerID, recipient, "", readerSessionID, after, sql.NullInt64{}, false, MaxPageMessages, math.MaxInt)
		if err != nil {
			return nil, err
		}
		for _, msg := range page.Messages {
			seqs = append(seqs, msg.Seq)
		}
		if !page.More {
			return seqs, nil
		}
	}
}
