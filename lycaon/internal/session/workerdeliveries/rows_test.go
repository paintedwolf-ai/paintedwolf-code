package workerdeliveries_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/session/workerdeliveries"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

const (
	deliveryService = "deliveries"
	workerSession   = "child"
	workerJob       = "job"
)

type bench struct {
	db         *db.Store
	deliveries *workerdeliveries.Store
	calls      int
}

func newBench(t *testing.T) *bench {
	t.Helper()
	database := testdbfixture.Open(t, "deliveries.db")
	testdbseed.InsertWorkerJob(t, database, workerJob, workerSession)
	return &bench{db: database, deliveries: workerdeliveries.New(database)}
}

// records opens the commit store as a new process would.
func (b *bench) records() *recordcommits.Store {
	return recordcommits.New(b.db, db.New(b.db), recordcommits.Options{
		Services: map[string]recordcommits.Service{deliveryService: workerdeliveries.NewRows(b.deliveries)},
	})
}

func report(brief string) *api.WorkerReportAcceptance {
	return &api.WorkerReportAcceptance{WorkerID: workerJob, Report: &api.WorkerCompletionReport{LegStatus: "partial", Brief: brief}, Grounding: &api.CitationGrounding{}}
}

// insert commits one row for each summary and leaves the call open.
func (b *bench) insert(ctx context.Context, call *recordcommits.Call, summaries ...string) error {
	b.calls++
	requests := make([]recordrelations.WriteRequest, len(summaries))
	for i, summary := range summaries {
		requests[i] = recordrelations.WriteRequest{
			Relation: recordrelations.Deliveries, Service: deliveryService, Op: recordrelations.RequestInsert, Settles: recordrelations.SettleInvocationEnd,
			Values: map[string]any{"leg_status": "partial", "summary": summary},
		}
	}
	accept := workerdeliveries.RowPreparer{Submit: func(_ context.Context, args map[string]any) (*api.WorkerReportAcceptance, error) {
		return report(args["summary"].(string)), nil
	}}
	p, err := call.Propose(ctx, fmt.Sprintf("op-%d", b.calls), requests, recordcommits.Admission{
		Admit: func(context.Context, []recordrelations.WriteRequest) (map[string]recordcommits.Preparer, error) {
			return map[string]recordcommits.Preparer{deliveryService: accept}, nil
		},
	})
	if err != nil {
		return err
	}
	_, err = call.Commit(ctx, p)
	return err
}

func (b *bench) delivered(t *testing.T) string {
	t.Helper()
	d, found, err := b.deliveries.Get(t.Context(), workerJob)
	testutil.FailErr(t, "read delivery", err)
	if !found {
		return ""
	}
	return d.Report.Report.Brief
}

func alreadyDelivered(err error) bool {
	var row *recordrelations.RequestRefusedError
	return errors.As(err, &row) && row.Code == policycode.CompleteLegRoundDelivered && row.Data["reason"] == "round_delivered"
}

// A job delivers once: what delivered first stands, and every later delivery is
// refused where it is made.
func TestAJobDeliversOnce(t *testing.T) {
	t.Run("a later call", func(t *testing.T) {
		b := newBench(t)
		call := b.records().Begin(workerSession, "call", "worker")
		testutil.FailErr(t, "deliver", b.insert(t.Context(), call, "first"))
		_, err := call.End(t.Context())
		testutil.FailErr(t, "end the call", err)
		if err := b.insert(t.Context(), b.records().Begin(workerSession, "later", "worker"), "second"); !alreadyDelivered(err) {
			t.Errorf("second delivery = %v", err)
		}
		if got := b.delivered(t); got != "first" {
			t.Errorf("the job delivered %q", got)
		}
	})
	t.Run("two rows of one commit", func(t *testing.T) {
		b := newBench(t)
		call := b.records().Begin(workerSession, "call", "worker")
		if err := b.insert(t.Context(), call, "first", "second"); !alreadyDelivered(err) {
			t.Errorf("two rows = %v", err)
		}
		_, err := call.End(t.Context())
		testutil.FailErr(t, "end the call", err)
		if got := b.delivered(t); got != "" {
			t.Errorf("a refused commit delivered %q", got)
		}
	})
	t.Run("two commits of one call", func(t *testing.T) {
		b := newBench(t)
		call := b.records().Begin(workerSession, "call", "worker")
		testutil.FailErr(t, "deliver by row", b.insert(t.Context(), call, "first"))
		if err := b.insert(t.Context(), call, "second"); !alreadyDelivered(err) {
			t.Errorf("second commit = %v", err)
		}
		if got := b.delivered(t); got != "" {
			t.Errorf("the job delivered %q before its command ended", got)
		}
		_, err := call.End(t.Context())
		testutil.FailErr(t, "end the call", err)
		if got := b.delivered(t); got != "first" {
			t.Errorf("the job delivered %q", got)
		}
	})
}

// An accepted row is delivered once although the host stops before the command
// ended, however often a later host recovers it.
func TestAnAcceptedRowIsDeliveredAfterARestart(t *testing.T) {
	b := newBench(t)
	testutil.FailErr(t, "deliver by row", b.insert(t.Context(), b.records().Begin(workerSession, "call", "worker"), "first"))
	for range 2 {
		testutil.FailErr(t, "recover", b.records().Recover(t.Context(), workerSession))
		if got := b.delivered(t); got != "first" {
			t.Fatalf("the job delivered %q", got)
		}
	}
	list, err := b.deliveries.OfSession(t.Context(), workerSession)
	testutil.FailErr(t, "list deliveries", err)
	if len(list) != 1 || list[0].JobID != workerJob || list[0].ToolCallID != "call" {
		t.Fatalf("the session delivered %+v", list)
	}
}
