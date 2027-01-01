// Package deliverytest delivers and reads worker reports for tests.
package deliverytest

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/session/workerdeliveries"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type reports func() []*api.WorkerReportAcceptance

func (r reports) Get(_ context.Context, jobID string) (workerdeliveries.Delivery, bool, error) {
	for _, report := range r() {
		if report.WorkerID == jobID {
			return workerdeliveries.Delivery{JobID: jobID, Report: report}, true, nil
		}
	}
	return workerdeliveries.Delivery{}, false, nil
}

// Of reads the given reports.
func Of(accepted ...*api.WorkerReportAcceptance) workerdeliveries.Reader {
	return reports(func() []*api.WorkerReportAcceptance { return accepted })
}

// FromCalls reads the reports that the results of a scripted transcript carry.
func FromCalls(transcript func() []api.Message) workerdeliveries.Reader {
	return reports(func() []*api.WorkerReportAcceptance {
		var out []*api.WorkerReportAcceptance
		for _, msg := range transcript() {
			if msg.ToolResult != nil && msg.ToolResult.WorkerReport != nil {
				out = append(out, msg.ToolResult.WorkerReport)
			}
		}
		return out
	})
}

// Record delivers an accepted report as the worker's row does: one commit,
// settled when its command ends.
func Record(t testing.TB, database db.Handle, session string, report *api.WorkerReportAcceptance) {
	t.Helper()
	relation, _ := recordrelations.Lookup(string(recordrelations.Deliveries))
	op, ok := relation.Write.OperationByID("deliveries.insert")
	if !ok {
		t.Fatal("deliveries takes no row")
	}
	store := recordcommits.New(database, db.New(database), recordcommits.Options{
		Services: map[string]recordcommits.Service{op.Service: workerdeliveries.NewRows(workerdeliveries.New(database))},
	})
	call := store.Begin(session, "deliver-"+report.WorkerID, "worker")
	proposal, err := call.Propose(t.Context(), "deliver-"+report.WorkerID, []recordrelations.WriteRequest{op.Request(recordrelations.Deliveries, recordrelations.WriteRequest{
		Op: recordrelations.RequestInsert, Values: map[string]any{"leg_status": string(report.Report.LegStatus), "summary": report.Report.Brief},
	})}, recordcommits.Admission{Admit: func(context.Context, []recordrelations.WriteRequest) (map[string]recordcommits.Preparer, error) {
		return map[string]recordcommits.Preparer{op.Service: workerdeliveries.RowPreparer{Submit: func(context.Context, map[string]any) (*api.WorkerReportAcceptance, error) {
			return report, nil
		}}}, nil
	}})
	testutil.FailErr(t, "propose the delivery", err)
	_, err = call.Commit(t.Context(), proposal)
	testutil.FailErr(t, "commit the delivery", err)
	_, err = call.End(t.Context())
	testutil.FailErr(t, "end the delivering command", err)
}
