package workerrecords

import (
	"context"
	"database/sql"

	"github.com/lycaon/lycaon/internal/db"
)

// outstandingList selects one recipient's outstanding messages and the page
// they are shown on.
type outstandingList struct {
	workerID        string
	recipient       Role
	readerSessionID string
	afterSeq        int64
	// workerName is shown on each of a coordinator's messages.
	workerName string
	// opening lists a round's opening instructions, which its frame shows.
	opening bool
	// withoutOpenings excludes the instructions that round opened with.
	withoutOpenings sql.NullInt64
	limit, maxBytes int
}

// openingInstructions selects the outstanding instructions after afterSeq that
// fit the instruction part of a round's frame.
func openingInstructions(w db.Workers, afterSeq int64) outstandingList {
	return outstandingList{
		workerID: w.ID, recipient: RoleWorker, readerSessionID: w.ChildSessionID.String, afterSeq: afterSeq,
		opening: true, limit: MaxFrameInstructions, maxBytes: MaxFrameInstructionBytes,
	}
}

func (l outstandingList) framing(f MessageFraming) PageFraming {
	switch {
	case l.opening:
		return f.Round
	case l.recipient == RoleCoordinator:
		return f.Coordinator
	}
	return f.Worker
}

// page reads the messages that fit, oldest first.
func (l outstandingList) page(ctx context.Context, q *db.Queries, source MessageFramingSource) (OutstandingPage, error) {
	if l.maxBytes <= 0 {
		l.maxBytes = MaxHistoryPageBytes
	}
	countCap := min(max(l.limit, 1), MaxPageMessages)
	excludeOpenings := int64(0)
	if l.withoutOpenings.Valid {
		excludeOpenings = 1
	}
	rows, err := q.ListOutstandingWorkerMessages(ctx, db.ListOutstandingWorkerMessagesParams{
		WorkerID:        l.workerID,
		RecipientRole:   string(l.recipient),
		AfterSeq:        l.afterSeq,
		RoundOrdinal:    l.withoutOpenings,
		ExcludeOpenings: excludeOpenings,
		ReaderSessionID: l.readerSessionID,
		PageLimit:       int64(countCap + 1),
	})
	if err != nil {
		return OutstandingPage{}, err
	}
	if len(rows) == 0 {
		return OutstandingPage{}, nil
	}
	known, err := source.inForce(ctx)
	if err != nil {
		return OutstandingPage{}, err
	}
	framing := l.framing(known)
	page := OutstandingPage{Bytes: framing.Bytes()}
	for i, row := range rows {
		m := messageFromRow(row)
		size := framing.Message + len(l.workerName) + m.textBytes()
		if i >= countCap || page.Bytes+size > l.maxBytes {
			page.More = true
			break
		}
		page.Messages = append(page.Messages, m)
		page.Bytes += size
	}
	if len(page.Messages) == 0 {
		return OutstandingPage{More: page.More}, nil
	}
	if err := attachReplyMetadata(ctx, q, l.workerID, page.Messages); err != nil {
		return OutstandingPage{}, err
	}
	return page, nil
}
