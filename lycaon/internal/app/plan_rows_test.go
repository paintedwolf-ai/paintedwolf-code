package app

import (
	"encoding/json"
	"testing"

	"github.com/lycaon/lycaon/internal/app/execution"
	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolhost"
	"github.com/lycaon/lycaon/internal/tools"
)

// Each plan row carries the turn that asked for it and that turn's surface, which
// decides what the row may change.
func TestAPlanRowCarriesItsTurnAndSurface(t *testing.T) {
	var tc tools.ToolContext
	tc.Turn.UserIntentID, tc.Turn.TurnSurfaceID = "turn", "implement_synthesis"
	rows, err := (&serveBuilder{execution: execution.Runtime{Host: &toolhost.Runtime{}}}).planRowPreparer(tc).Prepare(t.Context(), recordcommits.Commit{}, []recordrelations.WriteRequest{
		{Relation: recordrelations.Plan, Op: recordrelations.RequestUpdate},
		{Relation: recordrelations.PlanChecks, Op: recordrelations.RequestInsert, Values: map[string]any{"artifact_kind": "file"}},
	})
	testutil.FailErr(t, "prepare", err)
	if len(rows) != 2 {
		t.Fatalf("prepared %d rows", len(rows))
	}
	for i, raw := range rows {
		var row struct {
			TurnID     string `json:"turn_id"`
			ReportTurn bool   `json:"report_turn"`
		}
		testutil.FailErr(t, "decode", json.Unmarshal(raw, &row))
		if row.TurnID != "turn" || !row.ReportTurn {
			t.Errorf("row %d carries %+v", i, row)
		}
	}
}
