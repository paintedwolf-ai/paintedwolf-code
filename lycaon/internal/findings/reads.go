package findings

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/recordreads"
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
	WorkerID   string
	WorkerName string
	Read       ReadState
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
	Seq int64
	// After selects the findings shared after the one with this sequence.
	After int64
	// Limit bounds the answer; zero selects every finding.
	Limit    int
	WithBody bool
}

const sharedPage = 500

var _ recordreads.Ledger = (*SQLStore)(nil)

// Shared lists the findings the query selects, in the order they were shared.
func (s *SQLStore) Shared(ctx context.Context, query SharedQuery) ([]Shared, error) {
	if s == nil || s.queries == nil {
		return nil, fmt.Errorf("findings store not configured")
	}
	withBody := int64(0)
	if query.WithBody {
		withBody = 1
	}
	var out []Shared
	for after := query.After; ; after = out[len(out)-1].ID {
		page := sharedPage
		if query.Limit > 0 {
			page = min(page, query.Limit-len(out))
		}
		rows, err := s.queries.ListSharedFindings(ctx, db.ListSharedFindingsParams{
			WithBody: withBody, ReaderSessionID: db.NullString(strings.TrimSpace(query.ReaderSession)),
			SessionID: strings.TrimSpace(query.RootSession), AfterID: after, OnlyID: query.Seq, PageLimit: int64(page),
		})
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			out = append(out, Shared{Finding: findingFromRow(row), WorkerID: row.WorkerID, WorkerName: row.WorkerName, Read: ReadState(row.ReadState), ReadAt: row.ReadAt})
		}
		if len(rows) < page || len(out) == query.Limit {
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

func findingIDs(identities [][]string) ([]int64, error) {
	ids := make([]int64, 0, len(identities))
	for _, identity := range identities {
		if len(identity) != 1 {
			return nil, fmt.Errorf("finding identity has %d values", len(identity))
		}
		id, err := strconv.ParseInt(identity[0], 10, 64)
		if err != nil {
			return nil, fmt.Errorf("finding sequence: %w", err)
		}
		ids = append(ids, id)
	}
	return ids, nil
}

// NotReadRecords keeps the findings, named by sequence, that are addressed to
// the worker of sessionID and that it has yet to read.
func (s *SQLStore) NotReadRecords(ctx context.Context, sessionID string, identities [][]string) ([][]string, error) {
	ids, err := findingIDs(identities)
	if err != nil || len(ids) == 0 {
		return nil, err
	}
	unread, err := s.queries.ListFindingsToRead(ctx, db.NullString(strings.TrimSpace(sessionID)))
	if err != nil {
		return nil, err
	}
	var out [][]string
	for i, id := range ids {
		if slices.Contains(unread, id) {
			out = append(out, identities[i])
		}
	}
	return out, nil
}

// SettleRecords writes one answered request's reads and blocks in one
// transaction. The first read stands, a finding this request reads takes no
// block, and one that is not addressed to the reader records nothing.
func (s *SQLStore) SettleRecords(ctx context.Context, sessionID, responseID string, outcomes recordreads.Outcomes) error {
	read, err := findingIDs(outcomes.Whole)
	if err != nil {
		return err
	}
	screened, err := findingIDs(outcomes.Screened)
	if err != nil {
		return err
	}
	tx, err := s.database.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	q := s.queries.WithTx(tx)
	reader, now := db.NullString(strings.TrimSpace(sessionID)), timelayout.Format(time.Now().UTC())
	var written int64
	for _, id := range read {
		n, err := q.InsertSharedFindingRead(ctx, db.InsertSharedFindingReadParams{
			ReadAt: db.NullString(now), Source: string(ReadSourceQuery), Ref: strings.TrimSpace(responseID), FindingID: id, ReaderSessionID: reader,
		})
		if err != nil {
			return fmt.Errorf("record finding %d read: %w", id, err)
		}
		written += n
	}
	// A finding read above is no longer unread, so it takes no block.
	for _, id := range screened {
		n, err := q.InsertSharedFindingBlock(ctx, db.InsertSharedFindingBlockParams{
			Reason: string(BlockReasonScreened), At: now, FindingID: id, ReaderSessionID: reader,
		})
		if err != nil {
			return fmt.Errorf("record finding %d block: %w", id, err)
		}
		written += n
	}
	if written == 0 {
		return nil
	}
	worker, err := q.GetWorkerByChildSession(ctx, reader)
	if err != nil {
		return fmt.Errorf("read the worker that read findings: %w", err)
	}
	if err := s.announceTx(ctx, tx, worker.ProjectID, worker.SessionID, "read:"+worker.ID+":"+strings.TrimSpace(responseID)); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.outbox.Notify()
	return nil
}
