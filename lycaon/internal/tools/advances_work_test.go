package tools

import (
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestToolInvocationOutAdvancesWork(t *testing.T) {
	yes, no := true, false

	t.Run("nil out advances", func(t *testing.T) {
		var out *ToolInvocationOut
		if !out.AdvancesWork() {
			t.Fatal("nil ToolInvocationOut should advance")
		}
	})

	t.Run("empty out advances", func(t *testing.T) {
		out := &ToolInvocationOut{}
		if !out.AdvancesWork() {
			t.Fatal("empty ToolInvocationOut should advance")
		}
	})

	t.Run("explicit false without other effects does not advance", func(t *testing.T) {
		out := &ToolInvocationOut{Facts: guidance.ToolResultFacts{WorkflowAdvanced: &no}}
		if out.AdvancesWork() {
			t.Fatal("explicit false without other effects should not advance")
		}
	})

	t.Run("explicit true advances", func(t *testing.T) {
		out := &ToolInvocationOut{Facts: guidance.ToolResultFacts{WorkflowAdvanced: &yes}}
		if !out.AdvancesWork() {
			t.Fatal("explicit true should advance")
		}
	})

	t.Run("plan-only row writes with nil WorkflowAdvanced do not advance", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			writes []guidance.RowWrites
			rels   []string
		}{
			{"plan added", []guidance.RowWrites{{Relation: recordrelations.Plan, Write: "op/0/commit", Changed: 1}}, []string{"plan"}},
			{"plan unchanged", []guidance.RowWrites{{Relation: recordrelations.Plan, Write: "op/0/commit", Same: 1}}, nil},
			{"plan unmatched", []guidance.RowWrites{{Relation: recordrelations.Plan, Write: "op", Unmatched: recordrelations.WriteFormUpdate}}, nil},
			{"plan_checks added", []guidance.RowWrites{{Relation: recordrelations.PlanChecks, Write: "op/0/commit", Changed: 1}}, []string{"plan_checks"}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				out := &ToolInvocationOut{Facts: guidance.ToolResultFacts{RowWrites: tc.writes}}
				for _, rel := range tc.rels {
					out.RecordWritten(rel)
				}
				if out.AdvancesWork() {
					t.Fatalf("%s: AdvancesWork() = true, want false", tc.name)
				}
			})
		}
	})

	t.Run("plan bookkeeping plus real work effect advances", func(t *testing.T) {
		cases := []struct {
			name  string
			apply func(out *ToolInvocationOut)
		}{
			{"project file changed", func(out *ToolInvocationOut) { out.NoteFilesChanged() }},
			{"overlay promotion", func(out *ToolInvocationOut) { out.AddOverlayPromotion(&api.OverlayPromotion{}) }},
			{"user database changed", func(out *ToolInvocationOut) { out.RecordChangedDatabase("app.db") }},
			{"other relation written", func(out *ToolInvocationOut) { out.RecordWritten(string(recordrelations.SharedFindings)) }},
			{"other relation row write", func(out *ToolInvocationOut) {
				out.Facts = out.Facts.WithRowWrites(guidance.RowWrites{Relation: recordrelations.Workers, Write: "op/1/commit", Changed: 1})
			}},
			{"worker started", func(out *ToolInvocationOut) { out.RecordWorkerStart(api.WorkerDispatch{WorkerID: "w1"}) }},
			{"pending landing", func(out *ToolInvocationOut) { out.MarkPendingLanding() }},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				out := &ToolInvocationOut{
					Facts: guidance.ToolResultFacts{
						WorkflowAdvanced: &no,
						RowWrites:        []guidance.RowWrites{{Relation: recordrelations.Plan, Write: "op/0/commit", Changed: 1}},
					},
				}
				out.RecordWritten(string(recordrelations.Plan))
				tc.apply(out)
				if !out.AdvancesWork() {
					t.Fatalf("%s: AdvancesWork() = false, want true", tc.name)
				}
			})
		}
	})

	t.Run("plan bookkeeping plus scratch-only file edit does not advance", func(t *testing.T) {
		out := &ToolInvocationOut{
			Facts: guidance.ToolResultFacts{
				WorkflowAdvanced: &no,
				RowWrites:        []guidance.RowWrites{{Relation: recordrelations.Plan, Write: "op/0/commit", Changed: 1}},
			},
		}
		out.RecordWritten(string(recordrelations.Plan))
		// Scratch edits record FileEdits without NoteFilesChanged.
		out.RecordFileEdit(api.FileEditSnapshot{Path: "$scratch/notes.txt"})
		if out.AdvancesWork() {
			t.Fatal("scratch-only edit beside plan bookkeeping should not advance")
		}
	})
}
