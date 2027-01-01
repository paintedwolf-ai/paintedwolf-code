// Package decisiontest directs workers and decides on their results as a
// coordinator's rows do.
package decisiontest

import (
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/session/resultdecisions"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/recordcommitstest"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerops"
)

// Host is what carries out a decision.
type Host struct {
	DB      db.ReadHandle
	Merge   *worker.MergeService
	Results *workerops.Service
}

// Decide inserts one decision in the call of tc, which then ends. It returns
// what became of it, or why it was refused.
func (h Host) Decide(t testing.TB, tc tools.ToolContext, relation recordrelations.Name, values map[string]any) (resultdecisions.Decision, error) {
	t.Helper()
	rows := &worker.ResultDecisionRows{Store: resultdecisions.New(h.DB), Merge: h.Merge, Results: h.Results}
	id, records, err := recordcommitstest.Insert(t, h.DB, rows, tc.Identity.SessionID, tc.Identity.ToolCallID, "coordinator", relation, values)
	if err != nil {
		return resultdecisions.Decision{}, err
	}
	settled := rows.Settled(t.Context(), tc, records)
	decision, err := rows.Store.Get(t.Context(), id)
	testutil.FailErr(t, "read the decision", err)
	return decision, settled
}
