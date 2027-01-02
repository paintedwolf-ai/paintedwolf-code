package workerrecords

import (
	"context"
	"database/sql"
	"math"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/pkg/api"
)

// MessageState is one message's standing with its recipient. Sender and
// recipient see the same state.
type MessageState struct {
	Recipient Role
	Read      api.WorkerMessageReadState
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
	w, _, err := loadWorker(ctx, m.q, actor, workerID)
	if err != nil {
		return nil, err
	}
	openings, err := m.LatestRoundOpenings(ctx, actor, w.ID)
	if err != nil {
		return nil, err
	}
	out := map[int64]MessageState{}
	add := func(recipient Role, seq int64, state api.WorkerMessageReadState, readAt string) {
		out[seq] = MessageState{Recipient: recipient, Read: state, ReadAt: readAt, OpenedRound: openings[seq]}
	}
	for _, reader := range []struct {
		role      Role
		sessionID string
	}{{RoleCoordinator, w.SessionID}, {RoleWorker, w.ChildSessionID.String}} {
		// The outstanding set loads first, so a message read while this call runs
		// is in both sets and counts as read.
		seqs, err := outstandingSeqs(ctx, m.q, w.ID, reader.role, reader.sessionID)
		if err != nil {
			return nil, err
		}
		reads, err := m.Reads(ctx, actor, w.ID, reader.sessionID)
		if err != nil {
			return nil, err
		}
		blocks, err := m.Blocks(ctx, actor, w.ID, reader.sessionID)
		if err != nil {
			return nil, err
		}
		for _, seq := range seqs {
			add(reader.role, seq, api.WorkerMessageReadStateUnread, "")
		}
		for seq := range blocks {
			add(reader.role, seq, api.WorkerMessageReadStateBlocked, "")
		}
		// A read supersedes an earlier block.
		for seq, read := range reads {
			add(reader.role, seq, api.WorkerMessageReadStateRead, read.ReadAt)
		}
	}
	return out, nil
}

func outstandingSeqs(ctx context.Context, q *db.Queries, workerID string, recipient Role, readerSessionID string) ([]int64, error) {
	var seqs []int64
	for after := int64(0); ; after = seqs[len(seqs)-1] {
		page, err := listOutstandingWithQueries(ctx, q, workerID, recipient, "", "", readerSessionID, after, sql.NullInt64{}, sql.NullInt64{}, false, MaxPageMessages, math.MaxInt)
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

// InstructionWaiting reports whether the running round of jobID holds an
// instruction that came after its prompt and that its worker has not read.
func (m *Messages) InstructionWaiting(ctx context.Context, jobID string) (bool, error) {
	unread, err := m.q.HasUnreadRoundInstruction(ctx, jobID)
	return unread != 0, err
}
