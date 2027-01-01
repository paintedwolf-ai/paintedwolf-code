package shell

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"modernc.org/sqlite"

	"github.com/lycaon/lycaon/internal/howl/internal/admit"
	"github.com/lycaon/lycaon/internal/howl/internal/recordsql"
	"github.com/lycaon/lycaon/internal/howl/internal/sqlconn"
	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
)

// RecordRequestHost makes record relations writable for one session.
type RecordRequestHost struct {
	Store     *recordcommits.Store
	SessionID string
	Principal string
	// Context and Mode decide with the lease's Reach which relations are
	// writable and which rows.
	Context recordrelations.WriteContext
	Mode    recordrelations.WriteMode
	// Relations replaces the compiled catalog. Production leaves it nil.
	Relations []recordrelations.Relation
	// IDMinter allocates IDs for host-owned ID columns. It never reuses one.
	IDMinter func(ctx context.Context, relation, column string) (any, error)
	// Admission decides one commit. A transaction that also changes a root keeps
	// its writer lease while a person answers. A typed refusal refuses the commit.
	Admission func() recordcommits.Admission
	// Applied is told of each commit that was settled.
	Applied func(recordcommits.Record)
	// Unmatched is told of each statement that succeeded and wrote no row.
	Unmatched func(context.Context, UnmatchedWrite)
	// Settled hears what became of the work a call left for its end.
	Settled func(context.Context, []recordcommits.Record) error
	// Ended is told of each commit whose end part changed records.
	Ended func(recordcommits.Record)
	// OnOutcomeNotices receives declared outcome notices collected at the end
	// of a writing tool call, together with records settled at invocation end.
	OnOutcomeNotices func(recordcommits.CallOutcomeNoticesResult)
}

// UnmatchedWrite is a statement that succeeded and wrote no row.
type UnmatchedWrite struct {
	// ID stands for that one statement.
	ID       string
	Relation recordrelations.Name
	Form     recordrelations.WriteFormKind
	// Staged says that its transaction holds other rows, so the stored ones are
	// not those that the statement saw.
	Staged bool
}

// AdmitsWrites reports whether the session's mode and the kind of call allow
// record writes. The actor's Reach decides which.
func (h *RecordRequestHost) AdmitsWrites() bool {
	return h != nil && h.Store != nil && h.Context.AdmitsWrite() &&
		(h.Mode == recordrelations.WriteModeNormal || h.Mode == recordrelations.WriteModeAsk)
}

// writable returns the relations an actor with reach may write, by name.
func (h *RecordRequestHost) writable(reach *recordrelations.Reach) map[string]recordrelations.Relation {
	if reach == nil || !h.AdmitsWrites() {
		return nil
	}
	out := map[string]recordrelations.Relation{}
	for _, rel := range h.relations() {
		if reach.MayWrite(rel, h.Mode, h.Store.Serves) {
			out[admit.Fold(string(rel.Name))] = rel
		}
	}
	return out
}

func (h *RecordRequestHost) relations() []recordrelations.Relation {
	if h.Relations != nil {
		return h.Relations
	}
	return recordrelations.All()
}

func (h *RecordRequestHost) writeHost() recordsql.WriteHost {
	return recordsql.WriteHost{Context: h.Context, Mode: h.Mode}
}

// In returns the host for one kind of call.
func (h *RecordRequestHost) In(c recordrelations.WriteContext) *RecordRequestHost {
	if h == nil {
		return nil
	}
	in := *h
	in.Context = c
	return &in
}

// Begin opens the tool call that the call's connections share. The caller ends
// it once, after the last connection has closed.
func (h *RecordRequestHost) Begin(toolCallID string) *RecordRequests {
	if h == nil || h.Store == nil {
		return nil
	}
	call := h.Store.Begin(h.SessionID, toolCallID, h.Principal)
	call.OnEnd(h.OnOutcomeNotices)
	return &RecordRequests{host: h, call: call}
}

// RecordRequests is one tool call's use of the writable record relations.
type RecordRequests struct {
	host *RecordRequestHost
	call *recordcommits.Call
}

// explainRefusal adds to a refused record write
// what its table takes from an actor with reach.
func (r *RecordRequests) explainRefusal(reach *recordrelations.Reach, err error) {
	if invalid, ok := PlanInvalidRefusal(err); ok && r != nil && reach != nil && r.host.AdmitsWrites() {
		for _, rel := range r.host.relations() {
			if admit.Fold(string(rel.Name)) == admit.Fold(invalid.Table) {
				invalid.Accepts = reach.Statements(rel, r.host.Mode, r.host.Store.Serves)
			}
		}
	}

}

// In returns the call's requests for another kind of execution within it.
func (r *RecordRequests) In(c recordrelations.WriteContext) *RecordRequests {
	if r == nil {
		return nil
	}
	return &RecordRequests{host: r.host.In(c), call: r.call}
}

// End settles what the call left for its end.
func (r *RecordRequests) End(ctx context.Context) ([]recordcommits.Record, error) {
	if r == nil {
		return nil, nil
	}
	records, err := r.call.End(ctx)
	for _, rec := range records {
		if rec.EndOutcome != nil && rec.EndOutcome.Status == recordcommits.StatusApplied && r.host.Ended != nil {
			r.host.Ended(rec)
		}
		err = errors.Join(err, rec.Err())
	}
	if len(records) > 0 && r.host.Settled != nil {
		err = errors.Join(err, r.host.Settled(ctx, records))
	}
	return records, recordFailure(err)
}

// bind makes the invocation's record relations writable on this connection and
// returns them.
func (r *RecordRequests) bind(records *recordsql.Module, main *Lease, readonly bool) map[string]recordrelations.Relation {
	if r == nil || readonly {
		return nil
	}
	writable := r.host.writable(main.Reach)
	if len(writable) == 0 {
		return nil
	}
	if main.Records {
		records.BindWritable("main", writable, r.host.writeHost())
	}
	if r.host.IDMinter != nil {
		records.SetIDMinter(r.host.IDMinter)
	}
	return writable
}

// approved completes a transaction's requests and returns them once they are
// approved.
func (r *RecordRequests) approved(ctx context.Context, operationID string, requests []recordrelations.WriteRequest) (*recordcommits.Proposal, error) {
	if len(requests) == 0 {
		return nil, nil
	}
	if r == nil {
		return nil, fail(Admission, "record services unavailable")
	}
	if operationID == "" {
		return nil, fail(Admission, "a record write requires operation identity")
	}
	proposal, err := r.call.Propose(ctx, operationID, requests, r.host.admission())
	if err != nil {
		return nil, recordFailure(err)
	}
	return proposal, nil
}

// admission decides one commit, and gives a failed approval its kind.
func (h *RecordRequestHost) admission() recordcommits.Admission {
	if h.Admission == nil {
		return recordcommits.Admission{}
	}
	admission := h.Admission()
	if approve := admission.Approve; approve != nil {
		admission.Approve = func(ctx context.Context, requests []recordrelations.WriteRequest, answered recordcommits.Answered) error {
			return approvalFailure(approve(ctx, requests, answered))
		}
	}
	return admission
}

func approvalFailure(err error) error {
	switch {
	case err == nil, recordcommits.Refused(err), errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return err
	default:
		return classify(Admission, err)
	}
}

// recordFailure gives a store error the kind the host reports.
func recordFailure(err error) error {
	var missing *recordcommits.ServiceError
	var classified *failure
	switch {
	case err == nil:
		return nil
	case errors.Is(err, recordcommits.ErrUncertain):
		return classify(Uncertain, err)
	case errors.As(err, &classified):
		return err
	case recordcommits.Refused(err), errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return err
	case errors.Is(err, recordcommits.ErrHeld):
		return classify(RecordsHeld, err)
	case errors.Is(err, recordcommits.ErrOperationConflict):
		return classify(Stale, err)
	case errors.Is(err, recordcommits.ErrCallRequired), errors.Is(err, recordcommits.ErrStopped), errors.As(err, &missing):
		return classify(Admission, err)
	default:
		return classify(RecordsFailed, err)
	}
}

// beginRequests checks the saved-copy rule and marks the point a failed
// statement returns to.
func (s *session) beginRequests(p *admit.Plan, nonPersistable []string) error {
	if !p.HasRequestWrites() {
		return nil
	}
	sources := nonPersistableExcludingTargets(nonPersistable, p.RequestWrites)
	if err := s.copyState.checkRequest(p, sources); err != nil {
		return err
	}
	written := map[string]map[string]bool{}
	for o, cols := range p.RequestWriteCols {
		written[o.Name] = cols
	}
	s.records.SetStatement(recordsql.StatementWrite{Form: p.RequestForm, Columns: written, Untrusted: s.result.Untrusted || s.copyState.Untrusted()})
	s.records.SetCopyCheck(func(relation string, cols []string, vals map[string]any) error {
		return s.copyState.CheckHostRequest(HostRequest{Table: relation, Columns: cols, Payload: vals}, sources)
	})
	s.records.BeginStatementWrite()
	return nil
}

// endRequests keeps a statement's requests, or drops them when it failed. It
// returns why the statement failed.
func (s *session) endRequests(ctx context.Context, p *admit.Plan, auto bool, failed error) error {
	if !p.HasRequestWrites() {
		return failed
	}
	s.records.SetCopyCheck(nil)
	s.records.SetStatement(recordsql.StatementWrite{})
	switch {
	case failed == nil:
		s.records.CommitStatementWrite()
		if told := s.store.in.Records.host.Unmatched; told != nil && s.records.StatementRows() == 0 {
			for o := range p.RequestWrites {
				told(ctx, UnmatchedWrite{
					ID: fmt.Sprintf("%s/%d", s.store.in.OperationID, s.statements), Relation: recordrelations.Name(o.Name), Form: p.RequestForm,
					Staged: len(s.records.StagedRequests()) > 0,
				})
			}
		}
	case auto:
		return s.takeBack(ctx, failed)
	default:
		s.records.RollbackStatementWrite()
	}
	return failed
}

// commitRequests applies the requests of a transaction that changed no root.
// SQLite has committed first, because a deferred constraint on a TEMP table can
// still refuse the transaction.
func (s *workspaceStore) commitRequests(ctx context.Context, proposal *recordcommits.Proposal) (*recordcommits.Record, error) {
	if proposal == nil {
		return nil, nil
	}
	record, err := s.in.Records.call.Commit(ctx, proposal)
	return &record, err
}

func (s *workspaceStore) prepareRequests(ctx context.Context, generation int64, proposal *recordcommits.Proposal) (*recordcommits.Pending, error) {
	if proposal == nil {
		return nil, nil
	}
	pending, err := s.in.Records.call.Prepare(ctx, proposal, s.leases["main"].RootID, generation)
	if errors.Is(err, recordcommits.ErrUncertain) {
		s.unsettled = err
	}
	return pending, recordFailure(err)
}

// finishRequests settles the requests of a root commit while the writer lease
// is still held. When the root did not commit, the open transaction is rolled
// back and the root's history decides. It returns no record when the root kept
// nothing.
func (s *workspaceStore) finishRequests(ctx context.Context, pending *recordcommits.Pending, committed bool, generation int64) (*recordcommits.Record, error) {
	if pending == nil {
		return nil, nil
	}
	verdict := recordcommits.RootCommitted
	if !committed {
		ctx := context.WithoutCancel(ctx)
		verdict = recordcommits.RootUnknown
		if s.rollback(ctx) == nil {
			// The answer stays unknown when the root cannot be read.
			verdict, _ = rootVerdict(ctx, s.c, s.in.OperationID, generation)
		}
	}
	record, err := pending.Finish(ctx, verdict)
	if err != nil {
		// Another commit of this operation could look like this one in the
		// root's history, so the connection takes no more work.
		s.unsettled = err
	}
	if verdict == recordcommits.RootUntouched {
		return nil, err
	}
	return &record, err
}

// keepRecord reports a settled record in the result.
func (s *session) keepRecord(record *recordcommits.Record, err error) error {
	if err != nil || record == nil {
		return recordFailure(err)
	}
	s.result.Records = append(s.result.Records, *record)
	if s.store.in.Records != nil && s.store.in.Records.host.Applied != nil {
		s.store.in.Records.host.Applied(*record)
	}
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
	if err := q.QueryRowContext(ctx, "SELECT generation FROM main.howl_identity WHERE id=1").Scan(&current); err != nil {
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
	if err := c.QueryRowContext(ctx, "SELECT root FROM main.howl_identity WHERE id=1").Scan(&root); err != nil {
		return recordcommits.RootUnknown, err
	}
	if root != rootID {
		return recordcommits.RootReplaced, nil
	}
	return rootVerdict(ctx, c, operationID, generation)
}
