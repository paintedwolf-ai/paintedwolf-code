package workerrecords

import (
	"context"

	"github.com/lycaon/lycaon/internal/db"
)

// RoundHistory reads a worker's rounds and all message pages at one point in time.
// A round admitted during the read cannot leave a message without its round.
func (s *Store) RoundHistory(ctx context.Context, actor Actor, workerID string) ([]Round, []Message, error) {
	if err := actor.check(); err != nil {
		return nil, nil, err
	}
	tx, owned, err := db.PinReadSnapshot(ctx, s.handle)
	if err != nil {
		return nil, nil, err
	}
	if owned {
		defer func() { _ = tx.Rollback() }()
	}
	q := s.q.WithTx(tx)
	w, _, err := loadWorker(ctx, q, actor, workerID)
	if err != nil {
		return nil, nil, err
	}
	rounds, err := listRounds(ctx, q, w.ID)
	if err != nil {
		return nil, nil, err
	}
	var messages []Message
	for before := w.NextMessageSeq; ; before = messages[len(messages)-1].Seq {
		page, err := listMessagesBefore(ctx, q, w.ID, before, MaxPageMessages)
		if err != nil {
			return nil, nil, err
		}
		messages = append(messages, page...)
		if len(page) < MaxPageMessages {
			return rounds, messages, nil
		}
	}
}
