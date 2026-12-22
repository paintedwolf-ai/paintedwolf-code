package toolhost

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/portablepython"
)

func TestPythonDatabaseSettlementStopClassifications(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		in        *portablepython.DatabaseSettlement
		wantNil   bool
		wantCode  string
		wantFlag  string
		wantCount int64
	}{
		{name: "nil", in: nil, wantNil: true},
		{name: "published", in: &portablepython.DatabaseSettlement{Outcome: portablepython.DatabasePublished}, wantNil: true},
		{name: "overlay_pending", in: &portablepython.DatabaseSettlement{Outcome: portablepython.DatabaseOverlayPending}, wantNil: true},
		{
			name:     "conflict",
			in:       &portablepython.DatabaseSettlement{Outcome: portablepython.DatabaseRefused, Reason: "stale_generation", Objects: []string{"notes"}},
			wantCode: "COMMAND_DATABASE_STOPPED",
			wantFlag: "database_conflict",
		},
		{
			name: "partial_settlement",
			in: &portablepython.DatabaseSettlement{
				Outcome:          portablepython.DatabasePartialSettlement,
				RestoreAvailable: true,
				CommittedSteps:   []string{"root:main"},
				RootOutcomes:     []portablepython.DatabaseRootOutcome{{Root: "root.db", Outcome: portablepython.DatabasePublished, Generation: 2}},
			},
			wantCode:  "COMMAND_DATABASE_STOPPED",
			wantFlag:  "database_partial_settlement",
			wantCount: 1,
		},
		{
			name:     "discarded",
			in:       &portablepython.DatabaseSettlement{Outcome: portablepython.DatabaseDiscarded, DiscardedStatements: 3},
			wantCode: "COMMAND_DATABASE_STOPPED",
			wantFlag: "database_discarded",
		},
		{
			name:     "invalid_plan",
			in:       &portablepython.DatabaseSettlement{Outcome: portablepython.DatabaseRefused, Reason: "invalid_plan"},
			wantCode: "COMMAND_DATABASE_STOPPED",
			wantFlag: "database_plan_invalid",
		},
		{
			name: "unsupported_shape_from_root",
			in: &portablepython.DatabaseSettlement{
				Outcome: portablepython.DatabaseRefused,
				RootOutcomes: []portablepython.DatabaseRootOutcome{
					{Root: "root.db", Outcome: portablepython.DatabaseRefused, Code: shell.CodeShapeUnsupported, Reason: string(shell.ShapeNullableKey), Objects: []string{"notes"}},
				},
			},
			wantCode: shell.CodeShapeUnsupported,
		},
		{
			name:     "interrupted",
			in:       &portablepython.DatabaseSettlement{Outcome: portablepython.DatabaseInterrupted},
			wantCode: "COMMAND_DATABASE_STOPPED",
			wantFlag: "database_uncertain",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := PythonDatabaseSettlementStop(tc.in)
			if tc.wantNil {
				if got != nil {
					t.Fatalf("got %+v, want nil", got)
				}
				return
			}
			if got == nil || got.Code != tc.wantCode || !got.NoFallback {
				t.Fatalf("got %+v, want code %s NoFallback=true", got, tc.wantCode)
			}
			if tc.wantFlag != "" && got.Data[tc.wantFlag] != true {
				t.Fatalf("flag %s not set in %+v", tc.wantFlag, got.Data)
			}
			if tc.wantCount > 0 && got.Data["database_commits"] != tc.wantCount {
				t.Fatalf("database_commits = %v, want %d", got.Data["database_commits"], tc.wantCount)
			}
		})
	}
}

func TestDatabaseStopHandlesConflictAndUnsupportedShape(t *testing.T) {
	t.Parallel()
	shape := DatabaseStop(shell.Unsupported, &shell.UnsupportedShapeError{
		Code:   shell.CodeShapeUnsupported,
		Reason: shell.ShapeCrossTableTrigger,
		Object: "events",
	}, shell.Result{})
	if shape.Code != shell.CodeShapeUnsupported || shape.Data["database_shape_reason"] != string(shell.ShapeCrossTableTrigger) || !slices.Equal(shape.Data["database_objects"].([]string), []string{"events"}) {
		t.Fatalf("unexpected shape stop: %+v", shape)
	}
	conflict := DatabaseStop(shell.Stale, &shell.ConflictError{
		Reason:  "changeset_conflict",
		Objects: []string{"notes"},
	}, shell.Result{})
	if conflict.Code != "COMMAND_DATABASE_STOPPED" || conflict.Data["database_conflict"] != true || conflict.Data["database_kind"] != "changeset_conflict" || !slices.Equal(conflict.Data["database_objects"].([]string), []string{"notes"}) {
		t.Fatalf("unexpected conflict stop: %+v", conflict)
	}
}
