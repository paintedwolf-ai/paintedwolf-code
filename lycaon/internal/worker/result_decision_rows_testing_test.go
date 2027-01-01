package worker

import (
	"encoding/json"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/session/resultdecisions"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/recordcommitstest"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

// decideByRow reads the changes of a result, or inserts one decision on it as a
// command does and ends that command. It returns what the host reports.
func decideByRow(t *testing.T, sqlDB *db.Store, merge *MergeService, results *workerops.Service, tc tools.ToolContext, relation recordrelations.Name, values map[string]any) (string, error) {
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
	id, records, err := recordcommitstest.Insert(t, sqlDB, rows, session, tc.Identity.ToolCallID, "coordinator", relation, values)
	if err != nil {
		return "", err
	}
	settled := rows.Settled(ctx, tc, records)
	decision, err := rows.Store.Get(ctx, id)
	testutil.FailErr(t, "read the decision", err)
	if settled == nil && !json.Valid(decision.Report) {
		t.Fatalf("decision %+v reports nothing", decision)
	}
	return string(decision.Report), settled
}
