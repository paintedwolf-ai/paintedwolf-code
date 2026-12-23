package shell

import (
	"context"
	"database/sql"
	"errors"
	"sync"

	"github.com/lycaon/lycaon/internal/howl/internal/admit"
	"github.com/lycaon/lycaon/internal/howl/internal/sqlconn"
	"github.com/lycaon/lycaon/internal/howl/schema"
	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"modernc.org/sqlite"
)

// ErrReviewDenied marks a denial by a person or by policy. A failure of the
// approval service must not carry it.
var ErrReviewDenied = errors.New("request approval denied")

// RecordRequestHost makes record relations writable for one session.
type RecordRequestHost struct {
	Store     *recordcommits.Store
	SessionID string
	Principal string
	// WritableRecords is empty where the profile or the mode allows no write.
	WritableRecords map[string]recordrelations.WriteSpec
	// ReservedRequestNames cannot be shadowed by TEMP or attached objects.
	ReservedRequestNames []string
	// IDMinter allocates IDs for host-owned ID columns. It never reuses one.
	IDMinter func(ctx context.Context, relation, column string) (any, error)
	// Approve reviews a commit's requests. It is synchronous and does not wait
	// for a person.
	Approve func(context.Context, []recordrelations.WriteRequest) error
}

// Begin opens the tool call that the call's connections share. The caller ends
// it once, after the last connection has closed.
func (h *RecordRequestHost) Begin(toolCallID string) *RecordRequests {
	if h == nil || h.Store == nil {
		return nil
	}
	return &RecordRequests{host: h, call: h.Store.Begin(h.SessionID, toolCallID, h.Principal), kept: map[recordcommits.Key]recordcommits.Record{}}
}

// RecordRequests is one tool call's use of the writable record relations.
type RecordRequests struct {
	host *RecordRequestHost
	call *recordcommits.Call

	mu   sync.Mutex
	kept map[recordcommits.Key]recordcommits.Record
}

func (r *RecordRequests) keep(records ...recordcommits.Record) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, record := range records {
		r.kept[record.Key] = record
	}
}

// Saved counts the call's commits that changed a record.
func (r *RecordRequests) Saved() int {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, record := range r.kept {
		if record.Changed() {
			n++
		}
	}
	return n
}

// End settles what the call left for its end.
func (r *RecordRequests) End(ctx context.Context) ([]recordcommits.Record, error) {
	if r == nil {
		return nil, nil
	}
	records, err := r.call.End(ctx)
	r.keep(records...)
	for _, rec := range records {
		err = errors.Join(err, rec.Err())
	}
	return records, recordFailure(err)
}

// recordFailure gives a store error the kind the host reports.
func recordFailure(err error) error {
	var missing *recordcommits.ServiceError
	switch {
	case err == nil:
		return nil
	case errors.Is(err, recordcommits.ErrUncertain):
		return classify(Uncertain, err)
	case recordcommits.Refused(err), errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return err
	case errors.Is(err, recordcommits.ErrHeld):
		return classify(RecordsHeld, err)
	case errors.Is(err, recordcommits.ErrOperationConflict):
		return classify(Stale, err)
	case errors.Is(err, recordcommits.ErrCallRequired), errors.As(err, &missing):
		return classify(Admission, err)
	default:
		return classify(Execution, err)
	}
}

// bindRecords makes the invocation's record relations writable on this
// connection and returns them with the names it reserves.
func (s *session) bindRecords(main *Lease, readonly bool) (map[string]recordrelations.WriteSpec, map[string]bool) {
	if s.store.in.Records == nil {
		return nil, nil
	}
	host := s.store.in.Records.host
	writable := make(map[string]recordrelations.WriteSpec, len(host.WritableRecords))
	reserved := make(map[string]bool, len(host.ReservedRequestNames)+len(host.WritableRecords))
	for k, spec := range host.WritableRecords {
		folded := schema.Fold(k)
		reserved[folded] = true
		if readonly {
			continue
		}
		c := spec.Canonicalize()
		if c.Relation == "" {
			c.Relation = recordrelations.Name(folded)
		}
		writable[folded] = c
	}
	for _, name := range host.ReservedRequestNames {
		reserved[schema.Fold(name)] = true
	}
	if main.Records && !readonly && len(writable) > 0 {
		s.records.BindWriteSpecs("main", writable)
	}
	if host.IDMinter != nil {
		s.records.SetIDMinter(host.IDMinter)
	}
	return writable, reserved
}

// beginRequests checks the saved-copy rule and marks the point a failed
// statement returns to.
func (s *session) beginRequests(p *admit.Plan, nonPersistable []string) error {
	if !p.HasRequestWrites() {
		return nil
	}
	sources := nonPersistableExcludingTargets(nonPersistable, p.RequestWrites)
	if err := s.checkRequestCopy(p, sources); err != nil {
		return err
	}
	written := map[string]map[string]bool{}
	for o, cols := range p.RequestWriteCols {
		written[o.Name] = cols
	}
	s.records.SetWrittenColumns(written)
	s.records.SetCopyCheck(func(relation string, cols []string, vals map[string]any) error {
		return s.copyState.CheckHostRequest(HostRequest{Table: relation, Columns: cols, Payload: vals}, s.store.in.IsMintedID, sources)
	})
	s.records.BeginStatementWrite()
	return nil
}

func (s *session) checkRequestCopy(p *admit.Plan, sources []string) error {
	if !s.copyState.HasNonPersistable() && len(sources) == 0 {
		return nil
	}
	if ref, ok := s.copyState.Refused(); ok {
		return classify(RecordsCopyRefused, ref)
	}
	for o, cols := range p.RequestWriteCols {
		for col := range cols {
			if LookupWritableColumn(o.Name, col).Domain != CopyDomainProtected {
				continue
			}
			if err := s.copyState.CheckWrite(o.Name, sources); err != nil {
				return classify(RecordsCopyRefused, err)
			}
		}
	}
	return nil
}

// endRequests keeps a statement's requests, or drops them when it failed.
func (s *session) endRequests(ctx context.Context, p *admit.Plan, auto bool, failed error) {
	if !p.HasRequestWrites() {
		return
	}
	s.records.SetCopyCheck(nil)
	s.records.SetWrittenColumns(nil)
	switch {
	case failed == nil:
		s.records.CommitStatementWrite()
	case auto:
		s.rollbackUncommitted(ctx)
	default:
		s.records.RollbackStatementWrite()
	}
}

// approveRequests returns the transaction's requests once they are approved.
func (s *session) approveRequests(ctx context.Context) ([]recordrelations.WriteRequest, error) {
	requests := s.records.StagedRequests()
	if len(requests) == 0 {
		return nil, nil
	}
	if s.store.in.Records == nil {
		return nil, fail(Admission, "record services unavailable")
	}
	host := s.store.in.Records.host
	if s.store.in.OperationID == "" {
		return nil, fail(Admission, "a record write requires operation identity")
	}
	if host.Approve == nil {
		return requests, nil
	}
	shown := make([]recordrelations.WriteRequest, len(requests))
	for i, r := range requests {
		shown[i] = r.Clone()
	}
	err := host.Approve(ctx, shown)
	switch {
	case err == nil:
		return requests, nil
	case errors.Is(err, ErrReviewDenied), Kind(err) == ReviewDenied:
		return nil, classify(ReviewDenied, err)
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return nil, err
	default:
		return nil, classify(Admission, err)
	}
}

// commitRequests applies the requests of a transaction that changed no root.
// SQLite has committed first, because a deferred constraint on a TEMP table can
// still refuse the transaction.
func (s *session) commitRequests(ctx context.Context, requests []recordrelations.WriteRequest) error {
	if len(requests) == 0 {
		return nil
	}
	return s.keepRecord(s.store.in.Records.call.Commit(ctx, s.store.in.OperationID, requests))
}

func (s *session) prepareRequests(ctx context.Context, generation int64, requests []recordrelations.WriteRequest) (*recordcommits.Pending, error) {
	if len(requests) == 0 {
		return nil, nil
	}
	pending, err := s.store.in.Records.call.Prepare(ctx, s.store.in.OperationID, s.store.leases["main"].RootID, generation, requests)
	if errors.Is(err, recordcommits.ErrUncertain) {
		s.unsettled = err
	}
	return pending, recordFailure(err)
}

// finishRequests settles the requests of a root commit while the writer lease
// is still held. published is the root commit's own error. When it failed, the
// open transaction is rolled back and the root's history decides.
func (s *session) finishRequests(ctx context.Context, pending *recordcommits.Pending, committed bool, generation int64) error {
	if pending == nil {
		return nil
	}
	verdict := recordcommits.RootCommitted
	if !committed {
		ctx := context.WithoutCancel(ctx)
		verdict = recordcommits.RootUnknown
		if s.endTransaction(ctx) == nil {
			// The answer stays unknown when the root cannot be read.
			verdict, _ = rootVerdict(ctx, s.store.c, s.store.in.OperationID, generation)
		}
	}
	record, err := pending.Finish(ctx, verdict)
	if err != nil {
		// Another commit of this operation could look like this one in the
		// root's history, so the connection takes no more work.
		s.unsettled = err
	}
	if verdict == recordcommits.RootUntouched {
		return recordFailure(err)
	}
	return s.keepRecord(record, err)
}

func (s *session) keepRecord(record recordcommits.Record, err error) error {
	if err != nil {
		return recordFailure(err)
	}
	s.result.Records = append(s.result.Records, record)
	s.store.in.Records.keep(record)
	return recordFailure(record.Err())
}

type rowQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// rootVerdict asks a root's history for one operation's commit at generation.
// Every managed commit raises the generation by one and writes its receipt with
// it, so a row at that generation, or a generation just below it, settles the
// question. Anything else means this is not the history the commit was made in.
func rootVerdict(ctx context.Context, q rowQuerier, operationID string, generation int64) (recordcommits.RootVerdict, error) {
	var current int64
	if err := q.QueryRowContext(ctx, "SELECT generation FROM main.howl_owner WHERE id=1").Scan(&current); err != nil {
		return recordcommits.RootUnknown, err
	}
	var operation string
	err := q.QueryRowContext(ctx, "SELECT operation FROM main.howl_commits WHERE generation=?", generation).Scan(&operation)
	switch {
	case err == nil && operation == operationID:
		return recordcommits.RootCommitted, nil
	case err == nil, errors.Is(err, sql.ErrNoRows) && current == generation-1:
		return recordcommits.RootUntouched, nil
	case errors.Is(err, sql.ErrNoRows):
		return recordcommits.RootReplaced, nil
	default:
		return recordcommits.RootUnknown, err
	}
}

// ReadRootVerdict answers rootVerdict from a root's file. The caller holds the
// root's writer lease: opening the file may roll back a crashed transaction.
func ReadRootVerdict(ctx context.Context, path, rootID, operationID string, generation int64) (verdict recordcommits.RootVerdict, err error) {
	uri, err := privatePath(path, false, false)
	if err != nil {
		return recordcommits.RootUnknown, err
	}
	db, c, err := sqlconn.Open(ctx, sqlite.NewPrivateDriver(), uri)
	if err != nil {
		return recordcommits.RootUnknown, err
	}
	defer func() { err = errors.Join(err, c.Close(), db.Close()) }()
	var root string
	if err := c.QueryRowContext(ctx, "SELECT root FROM main.howl_owner WHERE id=1").Scan(&root); err != nil {
		return recordcommits.RootUnknown, err
	}
	if root != rootID {
		return recordcommits.RootReplaced, nil
	}
	return rootVerdict(ctx, c, operationID, generation)
}
