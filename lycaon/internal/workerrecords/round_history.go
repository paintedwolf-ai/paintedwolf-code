package workerrecords

import (
	"context"
	"database/sql"

	"github.com/lycaon/lycaon/internal/db"
)

// RoundHistory reads a worker's rounds and all message pages at one point in time.
// A round admitted during the read cannot leave a message without its round.
func (s *Store) RoundHistory(ctx context.Context, actor Actor, workerID string) ([]Round, []Message, error) {
	if err := actor.check(); err != nil {
		return nil, nil, err
	}
	var rounds []Round
	var messages []Message
	err := db.InReadSnapshot(ctx, s.handle, func(tx *sql.Tx) error {
		var err error
		rounds, messages, err = readRoundHistory(ctx, s.q.WithTx(tx), actor, workerID)
		return err
	})
	return rounds, messages, err
}

func readRoundHistory(ctx context.Context, q *db.Queries, actor Actor, workerID string) ([]Round, []Message, error) {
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
