package worker

import (
	"context"
	"database/sql"
	"encoding/json"
	"testing"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/session/resultdecisions"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

// decideByRow reads the changes of a result, or inserts one decision on it as a
// command does and ends that command. It returns what the host reports.
func decideByRow(t *testing.T, sqlDB *sql.DB, merge *MergeService, results *workerops.Service, tc tools.ToolContext, relation recordrelations.Name, values map[string]any) (string, error) {
	t.Helper()
	ctx, session := t.Context(), tc.Identity.SessionID
	if relation == recordrelations.ResultChanges {
		handle, _ := values["overlay_id"].(string)
		out, err := PreviewResult(ctx, merge, results, session, handle)
		if err != nil {
			return "", err
		}
		out.ResultHandle = handle
		projected, err := ProjectOverlayToolResult(out)
		testutil.FailErr(t, "project the changes", err)
		raw, err := literaljson.Marshal(projected)
		testutil.FailErr(t, "encode the changes", err)
		return string(raw), nil
	}
	rows := &ResultDecisionRows{Store: resultdecisions.New(sqlDB), Merge: merge, Results: results}
	declared, _ := recordrelations.Lookup(string(relation))
	op, ok := declared.Write.OperationByID(string(relation) + ".insert")
	if !ok {
		t.Fatalf("%s takes no row", relation)
	}
	request := op.Request(relation, recordrelations.WriteRequest{Op: recordrelations.RequestInsert, ID: uuid.NewString(), Values: rowOf(t, values)})
	store := recordcommits.New(sqlDB, db.New(sqlDB), recordcommits.Options{Services: map[string]recordcommits.Service{op.Service: rows}, Roots: committedRoots{}})
	call := store.Begin(session, tc.Identity.ToolCallID, "coordinator")
	proposal, err := call.Propose(ctx, tc.Identity.ToolCallID, []recordrelations.WriteRequest{request}, recordcommits.Admission{
		Admit: func(context.Context, []recordrelations.WriteRequest) (map[string]recordcommits.Preparer, error) {
			return map[string]recordcommits.Preparer{op.Service: rows}, nil
		},
	})
	if err != nil {
		return "", err
	}
	if _, err := call.Commit(ctx, proposal); err != nil {
		return "", err
	}
	records, err := call.End(ctx)
	testutil.FailErr(t, "end the command", err)
	settled := rows.Settled(ctx, tc, records)
	decision, err := rows.Store.Get(ctx, request.ID.(string))
	testutil.FailErr(t, "read the decision", err)
	if settled == nil && !json.Valid(decision.Report) {
		t.Fatalf("decision %+v reports nothing", decision)
	}
	return string(decision.Report), settled
}
