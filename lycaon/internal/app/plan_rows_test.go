package app

import (
	"encoding/json"
	"testing"

	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
)

// Each plan row carries the turn that asked for it and that turn's surface, which
// decides what the row may change.
func TestAPlanRowCarriesItsTurnAndSurface(t *testing.T) {
	var tc tools.ToolContext
	tc.Turn.UserIntentID, tc.Turn.TurnSurfaceID = "turn", "implement_synthesis"
	rows, err := planRowPreparer(tc).Prepare(t.Context(), recordcommits.Commit{}, []recordrelations.WriteRequest{
		{Relation: recordrelations.Plan, Op: recordrelations.RequestUpdate}, {Relation: recordrelations.PlanChecks, Op: recordrelations.RequestInsert},
	})
	testutil.FailErr(t, "prepare", err)
	if len(rows) != 2 {
		t.Fatalf("prepared %d rows", len(rows))
	}
	for i, raw := range rows {
		var row struct {
			TurnID    string `json:"turn_id"`
			SurfaceID string `json:"surface_id"`
		}
		testutil.FailErr(t, "decode", json.Unmarshal(raw, &row))
		if row.TurnID != "turn" || row.SurfaceID != "implement_synthesis" {
			t.Errorf("row %d carries %+v", i, row)
		}
	}
}
