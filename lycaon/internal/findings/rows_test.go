package findings_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/eventoutbox"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/findings"
	"github.com/lycaon/lycaon/internal/findings/findingstest"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/recordcommitstest"
	"github.com/lycaon/lycaon/pkg/api"
)

const (
	rowSession  = "rows"
	findingRows = "finding rows"
)

type rowsFixture struct {
	bench    *recordcommitstest.Bench
	store    *findingstest.Store
	preparer findings.RowPreparer
	ops      int
}

func newRowsFixture(t *testing.T) *rowsFixture {
	t.Helper()
	b := recordcommitstest.New(t, rowSession)
	f := &rowsFixture{bench: b, store: findingstest.Over(b.DB(), findings.NewSQLStore(b.DB()))}
	f.store.SetEventOutbox(eventoutbox.New(b.DB(), events.NewMemoryHub()))
	b.Services = map[string]recordcommits.Service{findingRows: &findings.RowService{Store: f.store.SQLStore}}
	b.Open()
	f.preparer = findings.RowPreparer{RootSession: rowSession, Author: "coordinator", Ground: func(context.Context, findings.Note, bool) error { return nil }}
	return f
}

func finding(summary, body, ref string) recordrelations.WriteRequest {
	return recordrelations.WriteRequest{
		Relation: recordrelations.SharedFindings, Service: findingRows, Op: recordrelations.RequestInsert, Settles: recordrelations.SettleCommit,
		Values: map[string]any{"summary": summary, "body": body, "ref": ref},
	}
}

func (f *rowsFixture) commit(t *testing.T, requests ...recordrelations.WriteRequest) (recordcommits.Record, error) {
	t.Helper()
	f.ops++
	op := "op-" + strings.Repeat("i", f.ops)
	call := f.bench.Store.Begin(rowSession, "call-"+op, "coordinator")
	p, err := call.Propose(t.Context(), op, requests, recordcommitstest.Admit(map[string]recordcommits.Preparer{findingRows: f.preparer}))
	if err != nil {
		return recordcommits.Record{}, err
	}
	record, err := call.Commit(t.Context(), p)
	_, endErr := call.End(t.Context())
	return record, errors.Join(err, record.Err(), endErr)
}

// A row is the finding that record_finding would have made: a repeat by the
// same author is one finding, with one event, whichever way it came.
func TestARowAndTheToolRecordOneFinding(t *testing.T) {
	f := newRowsFixture(t)
	appendFinding(t, f.store, rowSession, "coordinator", "seen", "a.go")
	record, err := f.commit(t, finding(" seen ", "", " a.go "), finding("new", "", "b.go"))
	testutil.FailErr(t, "commit", err)
	if rows := record.CommitOutcome.Rows; len(rows) != 2 || rows[0].Changed || !rows[1].Changed {
		t.Fatalf("results %+v", rows)
	}
	appendFinding(t, f.store, rowSession, "coordinator", "new", "b.go")
	rows := listFindings(t, f.store, rowSession, 10)
	var announced int
	testutil.FailErr(t, "count events", f.bench.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM event_outbox WHERE topic = ?`, api.EventTopicFindings).Scan(&announced))
	if len(rows) != 2 || announced != 2 {
		t.Fatalf("%d findings and %d events, want 2 of each", len(rows), announced)
	}
}

// Rows keep the limits of the tool, and one refused row refuses the commit.
func TestARefusedFindingLeavesNothing(t *testing.T) {
	unseen := &findings.InvalidError{Code: policycode.FindingUngrounded, Data: map[string]any{"reason": "reference_unobserved"}}
	for name, tc := range map[string]struct {
		row    recordrelations.WriteRequest
		ground error
		code   policycode.Code
	}{
		"no summary":        {finding(" ", "", "a.go"), nil, policycode.ToolArgsInvalid},
		"long summary":      {finding(strings.Repeat("ü", findings.SummaryMaxChars+1), "", "a.go"), nil, policycode.ToolArgsInvalid},
		"long body":         {finding("s", strings.Repeat("b", findings.BodyMaxBytes+1), "a.go"), nil, policycode.ToolArgsInvalid},
		"long reference":    {finding("s", "", strings.Repeat("r", findings.RefMaxBytes+1)), nil, policycode.ToolArgsInvalid},
		"no reference":      {finding("s", "", ""), nil, policycode.FindingUngrounded},
		"unseen reference":  {finding("s", "", "a.go"), unseen, policycode.FindingUngrounded},
		"evidence unloaded": {finding("s", "", "a.go"), errors.New("no ledger"), policycode.Code{}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newRowsFixture(t)
			f.preparer.Ground = func(_ context.Context, n findings.Note, _ bool) error {
				if n.Summary == "good" {
					return nil
				}
				return tc.ground
			}
			_, err := f.commit(t, finding("good", "", "a.go"), tc.row)
			var refused *recordrelations.RequestRefusedError
			if err == nil || errors.As(err, &refused) != (tc.code != policycode.Code{}) || refused != nil && refused.Code != tc.code {
				t.Fatalf("refused with %v, want %q", err, tc.code)
			}
			if rows := listFindings(t, f.store, rowSession, 10); len(rows) != 0 {
				t.Fatalf("refused commit left %d findings", len(rows))
			}
		})
	}
}

// Without an author, a session or evidence to check against, no finding is taken.
func TestFindingRowsNeedTheirAuthorities(t *testing.T) {
	for name, drop := range map[string]func(*findings.RowPreparer){
		"session":  func(p *findings.RowPreparer) { p.RootSession = "" },
		"author":   func(p *findings.RowPreparer) { p.Author = "" },
		"evidence": func(p *findings.RowPreparer) { p.Ground = nil },
	} {
		t.Run(name, func(t *testing.T) {
			f := newRowsFixture(t)
			drop(&f.preparer)
			if _, err := f.commit(t, finding("s", "", "a.go")); err == nil {
				t.Fatal("a finding was taken")
			}
		})
	}
}

// Each finding of a commit is audited once, those behind a refused one too, so
// that a commit counts for its author as the same calls of the tool do.
func TestEveryFindingOfACommitIsAuditedOnce(t *testing.T) {
	f := newRowsFixture(t)
	var audited []string
	f.preparer.Ground = func(_ context.Context, n findings.Note, _ bool) error {
		audited = append(audited, n.Summary)
		if n.Summary == "seen" {
			return nil
		}
		return &findings.InvalidError{Code: policycode.FindingUngrounded, Data: map[string]any{"about": n.Summary}}
	}
	_, err := f.commit(t, finding("seen", "", "a.go"), finding("first", "", "b.go"), finding("second", "", "c.go"))
	var refused *recordrelations.RequestRefusedError
	if !errors.As(err, &refused) || refused.Data["about"] != "first" {
		t.Fatalf("refused with %v, want the first refused finding", err)
	}
	if want := []string{"seen", "first", "second"}; !slices.Equal(audited, want) {
		t.Fatalf("audited %v, want %v", audited, want)
	}
}

// A row that waited for a person is judged by what is true then, as one that was
// judged before.
func TestARowIsJudgedAgainAfterItsApproval(t *testing.T) {
	f := newRowsFixture(t)
	var judged []bool
	f.preparer.Ground = func(_ context.Context, _ findings.Note, again bool) error {
		judged = append(judged, again)
		return nil
	}
	call := f.bench.Store.Begin(rowSession, "call", "coordinator")
	admit := recordcommitstest.Admit(map[string]recordcommits.Preparer{findingRows: f.preparer})
	admit.Approve = func(ctx context.Context, _ []recordrelations.WriteRequest, answered recordcommits.Answered) error {
		_, err := answered(ctx, "approval")
		return err
	}
	p, err := call.Propose(t.Context(), "op", []recordrelations.WriteRequest{finding("new", "", "a.go")}, admit)
	testutil.FailErr(t, "propose", err)
	record, err := call.Commit(t.Context(), p)
	testutil.FailErr(t, "commit", errors.Join(err, record.Err()))
	if !slices.Equal(judged, []bool{false, true}) {
		t.Errorf("judged again = %v", judged)
	}
}
