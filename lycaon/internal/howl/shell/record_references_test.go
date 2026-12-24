package shell

import (
	"testing"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/recordcommitstest"
)

// A reference column takes the rows that the actor can read. A missing row and
// a withheld one get the same refusal.
func TestReferenceColumnTakesOnlyReadableRows(t *testing.T) {
	relations := recordcommitstest.Relations(func(specs map[recordrelations.Name]*recordrelations.WriteSpec) {
		specs[recordrelations.SharedFindings].Columns["ref"] = recordrelations.WriteColumnSpec{
			Authority:  recordrelations.ColumnAgent,
			References: &recordrelations.ColumnReference{Relation: recordrelations.Messages, Column: "message_id"},
		}
	})
	withheld := recordcommitstest.Reach("s")
	withheld.Kinds = map[recordrelations.Kind]bool{recordrelations.CoordinationKind: true}
	for _, tc := range []struct {
		name, value string
		reach       *recordrelations.Reach
		admitted    bool
	}{
		{"a readable row", "'m-1'", recordcommitstest.Reach("s"), true},
		{"no reference", "NULL", recordcommitstest.Reach("s"), true},
		{"a missing row", "'m-2'", recordcommitstest.Reach("s"), false},
		{"a withheld row", "'m-1'", withheld, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newRecordsHost(t)
			h.reach = tc.reach
			_, _, err := h.run("op", relations, recordsPath, "INSERT INTO shared_findings(summary, body, ref) VALUES ('s', 'b', "+tc.value+")")
			applied := h.bench.Effects(recordcommitstest.Findings, "")
			if tc.admitted {
				testutil.FailErr(t, "insert", err)
				if len(applied) != 1 {
					t.Fatalf("applied %v", applied)
				}
				return
			}
			refused, ok := PlanInvalidRefusal(err)
			if !ok || refused.Reason != string(recordrelations.ReasonReferenceNotFound) || len(applied) != 0 {
				t.Fatalf("refusal %v, applied %v", err, applied)
			}
		})
	}
}
