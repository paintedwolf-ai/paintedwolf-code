package toolhost

import (
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
)

func TestRecordOutcomeNoticesCollectedAndRenderedFromCatalog(t *testing.T) {
	t.Parallel()

	records := []recordcommits.Record{
		{
			CommitOutcome: &recordcommits.Outcome{
				Status: recordcommits.StatusApplied,
				Rows: []recordcommits.RowResult{
					{Relation: recordrelations.PathReservations, RowID: "src/b.go", Changed: true, Outcome: "reserved"},
					{Relation: recordrelations.PathReservations, RowID: "src/a.go", Changed: false, Outcome: "blocked"},
					{Relation: recordrelations.PathReservations, RowID: "src/c.go", Changed: true, Outcome: "reserved_normalized"},
					{Relation: recordrelations.PathReservations, RowID: "", Changed: false, Outcome: "blocked"},
					{Relation: recordrelations.PathReservations, RowID: "src/skip.go", Changed: true, Outcome: ""},
					{Relation: recordrelations.Name("unknown_relation"), RowID: "x", Changed: false, Outcome: "blocked"},
				},
			},
			EndOutcome: &recordcommits.Outcome{
				Status: recordcommits.StatusUnchanged,
				Rows: []recordcommits.RowResult{
					{Relation: recordrelations.PathReservations, RowID: "src/d.go", Changed: false, Outcome: "blocked"},
					{Relation: recordrelations.PathReservations, RowID: "src/e", Changed: false, Outcome: "blocked_nested", Other: "src/e/f.go"},
				},
			},
		},
		{
			CommitOutcome: &recordcommits.Outcome{
				Status: recordcommits.StatusRefused,
				Rows: []recordcommits.RowResult{
					{Relation: recordrelations.PathReservations, RowID: "src/refused.go", Changed: false, Outcome: "blocked"},
				},
			},
		},
	}

	raw := recordcommits.OutcomeNotices(records)
	facts := make([]guidance.RecordOutcomeNotice, len(raw))
	for i, n := range raw {
		facts[i] = guidance.RecordOutcomeNotice{Relation: n.Relation, RowID: n.RowID, Outcome: n.Outcome, Other: n.Other}
	}
	lines := guidance.RenderRecordOutcomeNotices(facts)
	want := []string{
		"path_reservations src/a.go: held by another worker; not reserved",
		"path_reservations src/c.go: stored under normalized path",
		"path_reservations: held by another worker; not reserved",
		"path_reservations src/d.go: held by another worker; not reserved",
		"path_reservations src/e: another worker holds src/e/f.go; not reserved",
	}
	if !slices.Equal(lines, want) {
		t.Fatalf("RenderRecordOutcomeNotices = %#v, want %#v", lines, want)
	}
}

// Every relation declaring outcome_notices in the catalog has every declared
// outcome collected by recordcommits.OutcomeNotices and rendered by
// guidance.RenderRecordOutcomeNotices for every write-admitting context.
func TestEveryRelationOutcomeNoticeIsCollectedAndRendered(t *testing.T) {
	t.Parallel()
	writeContexts := []recordrelations.WriteContext{
		recordrelations.WriteContextForegroundSQLite,
		recordrelations.WriteContextForegroundPython,
	}
	for _, ctx := range writeContexts {
		if !ctx.AdmitsWrite() {
			t.Fatalf("expected %s to admit writes", ctx)
		}
	}
	checked := 0
	for _, rel := range recordrelations.All() {
		if rel.Write == nil || len(rel.Write.OutcomeNotices) == 0 {
			continue
		}
		for outcome := range rel.Write.OutcomeNotices {
			wantText := rel.Write.OutcomeNotice(outcome, "row-2")
			checked++
			for _, partKind := range []string{"commit", "end"} {
				rec := recordcommits.Record{}
				o := &recordcommits.Outcome{
					Status: recordcommits.StatusUnchanged,
					Rows:   []recordcommits.RowResult{{Relation: rel.Name, RowID: "row-1", Outcome: outcome, Other: "row-2"}},
				}
				if partKind == "commit" {
					rec.CommitOutcome = o
				} else {
					rec.EndOutcome = o
				}
				collected := recordcommits.OutcomeNotices([]recordcommits.Record{rec})
				if len(collected) != 1 || collected[0].Relation != rel.Name || collected[0].RowID != "row-1" || collected[0].Outcome != outcome {
					t.Fatalf("%s/%s (%s): OutcomeNotices = %+v", rel.Name, outcome, partKind, collected)
				}
				rendered := guidance.RenderRecordOutcomeNotices([]guidance.RecordOutcomeNotice{{
					Relation: collected[0].Relation, RowID: collected[0].RowID, Outcome: collected[0].Outcome, Other: collected[0].Other,
				}})
				if len(rendered) != 1 || !strings.Contains(rendered[0], "row-1") || !strings.Contains(rendered[0], strings.TrimSpace(wantText)) {
					t.Fatalf("%s/%s (%s): RenderRecordOutcomeNotices = %#v, want %q", rel.Name, outcome, partKind, rendered, wantText)
				}
			}
		}
	}
	if checked == 0 {
		t.Fatal("expected at least one relation with declared outcome_notices")
	}
}
