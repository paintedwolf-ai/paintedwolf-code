package findings

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/timelayout"
)

// ReadState is what a worker has seen of a finding addressed to it. It is empty
// for a session the finding is not addressed to: the worker that shared it, one
// started under a later request, and the coordinator.
type ReadState string

const (
	ReadStateUnread  ReadState = "unread"
	ReadStateRead    ReadState = "read"
	ReadStateBlocked ReadState = "blocked"
)

// ReadSource records how a finding's complete summary reached a worker's model.
type ReadSource string

const (
	ReadSourcePresented ReadSource = "presented"
	ReadSourceQuery     ReadSource = "query"
)

// BlockReason records why a finding's summary could not be shown whole.
type BlockReason string

const BlockReasonScreened BlockReason = "screened"

// Shared is one finding as a reader sees it.
type Shared struct {
	Finding
	// WorkerID is the worker that shared it, empty when none is recorded.
	WorkerID string
	Read     ReadState
	// ReadAt is empty until the reader has read it, and for a read recorded
	// before read times were kept.
	ReadAt string
}

// SharedQuery selects findings of one root session.
type SharedQuery struct {
	RootSession string
	// ReaderSession is the session whose read state each row carries.
	ReaderSession string
	// Seq selects one finding when it is not zero.
	Seq      int64
	WithBody bool
}

const sharedPage = 500

// Shared lists every finding the query selects, in the order they were shared.
func (s *SQLStore) Shared(ctx context.Context, query SharedQuery) ([]Shared, error) {
	if s == nil || s.queries == nil {
		return nil, fmt.Errorf("findings store not configured")
	}
	withBody := int64(0)
	if query.WithBody {
		withBody = 1
	}
	var out []Shared
	for after := int64(0); ; after = out[len(out)-1].ID {
		rows, err := s.queries.ListSharedFindings(ctx, db.ListSharedFindingsParams{
			WithBody: withBody, ReaderSessionID: db.NullString(strings.TrimSpace(query.ReaderSession)),
			SessionID: strings.TrimSpace(query.RootSession), AfterID: after, OnlyID: query.Seq, PageLimit: sharedPage,
		})
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			finding := findingFromRow(row.ID, "", row.Summary, row.Ref, row.Body, row.CreatedAt)
			finding.HasBody = row.HasBody != 0
			out = append(out, Shared{Finding: finding, WorkerID: row.WorkerID, Read: ReadState(row.ReadState), ReadAt: row.ReadAt})
		}
		if len(rows) < sharedPage {
			return out, nil
		}
	}
}

// Addressed counts the findings addressed to one worker.
type Addressed struct {
	Total, Unread int64
}

// Addressed counts the findings addressed to the worker of readerSession.
func (s *SQLStore) Addressed(ctx context.Context, readerSession string) (Addressed, error) {
	if s == nil || s.queries == nil {
		return Addressed{}, fmt.Errorf("findings store not configured")
	}
	row, err := s.queries.CountAddressedFindings(ctx, db.NullString(strings.TrimSpace(readerSession)))
	return Addressed{Total: row.Addressed, Unread: row.Unread}, err
}

// Outcomes are the findings one answered request settled for its worker.
type Outcomes struct {
	Queried  []int64
	Screened []int64
}

// RecordOutcomes writes one answered request's reads and blocks in one
// transaction. The first read stands, a finding this request reads takes no
// block, and one that is not addressed to the reader records nothing.
func (s *SQLStore) RecordOutcomes(ctx context.Context, readerSession string, outcomes Outcomes, ref string) error {
	if s == nil || s.database == nil {
		return fmt.Errorf("findings store not configured")
	}
	if len(outcomes.Queried)+len(outcomes.Screened) == 0 {
		return nil
	}
	tx, err := s.database.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	q := s.queries.WithTx(tx)
	reader, now := db.NullString(strings.TrimSpace(readerSession)), timelayout.Format(time.Now().UTC())
	for _, id := range outcomes.Queried {
		if _, err := q.InsertSharedFindingRead(ctx, db.InsertSharedFindingReadParams{
			ReadAt: db.NullString(now), Source: string(ReadSourceQuery), Ref: strings.TrimSpace(ref), FindingID: id, ReaderSessionID: reader,
		}); err != nil {
			return fmt.Errorf("record finding %d read: %w", id, err)
		}
	}
	// A finding read above is no longer unread, so it takes no block.
	for _, id := range outcomes.Screened {
		if _, err := q.InsertSharedFindingBlock(ctx, db.InsertSharedFindingBlockParams{
			Reason: string(BlockReasonScreened), At: now, FindingID: id, ReaderSessionID: reader,
		}); err != nil {
			return fmt.Errorf("record finding %d block: %w", id, err)
		}
	}
	return tx.Commit()
}
