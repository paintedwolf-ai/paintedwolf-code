package decisiontest

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/recordcommitstest"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/recordaccess"
	"github.com/lycaon/lycaon/internal/worker"
)

// WorkerRow starts, instructs or stops a worker by one row in the call of tc,
// through the check of its owner and the service that a command's rows reach.
func WorkerRow(t testing.TB, records *recordcommits.Store, rows *worker.WorkerRows, tc tools.ToolContext, row recordcommitstest.Row) (recordcommits.RowResult, error) {
	t.Helper()
	service, err := recordrelations.WriteService(recordrelations.Workers)
	testutil.FailErr(t, "find the service of workers", err)
	if err := row.Authorize(t, recordaccess.Topology(tc)); err != nil {
		return recordcommits.RowResult{}, err
	}
	out, err := recordcommitstest.Write(t, records, tc.Identity.SessionID, tc.Identity.ToolCallID, recordcommits.Admission{
		Admit: func(context.Context, []recordrelations.WriteRequest) (map[string]recordcommits.Preparer, error) {
			return map[string]recordcommits.Preparer{service: worker.WorkerRowPreparer{Rows: rows, Tool: tc}}, nil
		},
	}, row)
	if err != nil {
		return recordcommits.RowResult{}, err
	}
	return out[0], nil
}
