package toolhost

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/tools"
)

func TestPythonDatabaseSettlementStopClassifications(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name           string
		in             *portablepython.DatabaseSettlement
		report         *pythonruntime.SettlementReport
		wantNil        bool
		wantCode       string
		wantFlag       string
		wantNotFlag    string
		wantDBCommits  int64
		wantPubFiles   int64
		wantOverlayPen bool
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
			name: "partial_settlement_db_committed_late_file_conflict",
			in: (portablepython.SettlementDecision{
				ExecutionID:      "exec-1",
				Kind:             portablepython.CommitKindMixed,
				Decision:         portablepython.DatabasePartialSettlement,
				OverlayPending:   true,
				RestoreAvailable: true,
				CommittedSteps:   []string{"root:main"},
				RootOutcomes:     []portablepython.DatabaseRootOutcome{{Root: "root.db", Outcome: portablepython.DatabasePublished, Generation: 2}},
			}).ToDatabaseSettlement(),
			wantCode:       "COMMAND_DATABASE_STOPPED",
			wantFlag:       "database_partial_settlement",
			wantDBCommits:  1,
			wantOverlayPen: true,
		},
		{
			name: "partial_settlement_file_steps_do_not_imply_db_commit",
			in: (portablepython.SettlementDecision{
				ExecutionID:    "exec-2",
				Kind:           portablepython.CommitKindFileOnly,
				Decision:       portablepython.DatabasePartialSettlement,
				CommittedSteps: []string{"file:a.txt"},
			}).ToDatabaseSettlement(),
			report: &pythonruntime.SettlementReport{
				Published: []pythonruntime.PublishedArtifact{{Target: pythonruntime.ArtifactTarget{RelPath: "a.txt"}}},
			},
			wantCode:      "COMMAND_DATABASE_STOPPED",
			wantFlag:      "database_partial_settlement",
			wantDBCommits: 0,
			wantPubFiles:  1,
		},
		{
			name:     "discarded",
			in:       &portablepython.DatabaseSettlement{Outcome: portablepython.DatabaseDiscarded, DiscardedStatements: 3},
			wantCode: "COMMAND_DATABASE_STOPPED",
			wantFlag: "database_discarded",
		},
		{
			name:        "protected_copy_refused_distinct_from_invalid_plan",
			in:          &portablepython.DatabaseSettlement{Outcome: portablepython.DatabaseRefused, Reason: "protected_copy_refused"},
			wantCode:    "COMMAND_DATABASE_STOPPED",
			wantFlag:    "database_protected_copy_refused",
			wantNotFlag: "database_plan_invalid",
		},
		{
			name:        "invalid_plan_distinct_from_protected_copy",
			in:          &portablepython.DatabaseSettlement{Outcome: portablepython.DatabaseRefused, Reason: "invalid_plan"},
			wantCode:    "COMMAND_DATABASE_STOPPED",
			wantFlag:    "database_plan_invalid",
			wantNotFlag: "database_protected_copy_refused",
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
			name: "interrupted_preserves_confirmed_db_root",
			in: (portablepython.SettlementDecision{
				ExecutionID:    "exec-3",
				Kind:           portablepython.CommitKindRootOnly,
				Decision:       portablepython.DatabaseInterrupted,
				CommittedSteps: []string{"root:main"},
				RootOutcomes:   []portablepython.DatabaseRootOutcome{{Root: "root.db", Outcome: portablepython.DatabasePublished, Generation: 3}},
			}).ToDatabaseSettlement(),
			wantCode:      "COMMAND_DATABASE_STOPPED",
			wantFlag:      "database_uncertain",
			wantDBCommits: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := PythonDatabaseSettlementStop(tc.in, tc.report)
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
			if tc.wantNotFlag != "" && got.Data[tc.wantNotFlag] == true {
				t.Fatalf("flag %s must not be set in %+v", tc.wantNotFlag, got.Data)
			}
			if tc.wantCode == "COMMAND_DATABASE_STOPPED" {
				if got.Data["database_commits"] != tc.wantDBCommits {
					t.Fatalf("database_commits = %v, want %d", got.Data["database_commits"], tc.wantDBCommits)
				}
				if got.Data["database_published_files"] != tc.wantPubFiles {
					t.Fatalf("database_published_files = %v, want %d", got.Data["database_published_files"], tc.wantPubFiles)
				}
				if (got.Data["database_overlay_pending"] == true) != tc.wantOverlayPen {
					t.Fatalf("database_overlay_pending = %v, want %t", got.Data["database_overlay_pending"], tc.wantOverlayPen)
				}
			}
		})
	}
}

func TestPythonTerminalRejectionPreservesConfirmedDatabaseEffects(t *testing.T) {
	t.Parallel()
	resp := &portablepython.ToolResponse{
		Stop: &pythonruntime.TerminalStop{
			Code:   pythonruntime.StopRevisionConflict,
			Reason: "file changed concurrently",
		},
		Settlement: &pythonruntime.SettlementReport{
			Published: []pythonruntime.PublishedArtifact{{Target: pythonruntime.ArtifactTarget{RelPath: "a.txt"}}},
			Conflicts: []pythonruntime.RevisionConflict{{Target: pythonruntime.ArtifactTarget{RelPath: "b.txt"}, ExpectedRevision: "r1", ActualRevision: "r2"}},
		},
		Databases: &portablepython.DatabaseSettlement{
			Outcome:          portablepython.DatabasePartialSettlement,
			RestoreAvailable: true,
			OverlayPending:   true,
			RootOutcomes:     []portablepython.DatabaseRootOutcome{{Root: "root.db", Outcome: portablepython.DatabasePublished, Generation: 2}},
		},
	}
	got := pythonTerminalRejectionForTurn(resp, tools.ToolContext{})
	if got == nil || got.Code != string(pythonruntime.StopRevisionConflict) {
		t.Fatalf("got %+v, want %s", got, pythonruntime.StopRevisionConflict)
	}
	if got.Data["database_commits"] != int64(1) || got.Data["database_published_files"] != int64(1) || got.Data["prior_completed_effects"] != 2 || got.Data["database_restore_available"] != true || got.Data["database_overlay_pending"] != true {
		t.Fatalf("confirmed database/file effects not preserved: %+v", got.Data)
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
