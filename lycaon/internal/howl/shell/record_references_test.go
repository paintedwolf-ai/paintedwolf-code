package shell

import (
	"testing"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/recordcommitstest"
)

// findingsReferToMessages is the test catalog with a finding's ref naming a message.
func findingsReferToMessages() []recordrelations.Relation {
	return recordcommitstest.Relations(func(specs map[recordrelations.Name]*recordrelations.WriteSpec) {
		specs[recordrelations.SharedFindings].Columns["ref"] = recordrelations.WriteColumnSpec{
			Authority:  recordrelations.ColumnAgent,
			References: &recordrelations.ColumnReference{Relation: recordrelations.Messages, Column: "message_id"},
		}
	})
}

// A reference column takes the rows that the actor can read. A missing row and
// a withheld one get the same refusal.
func TestReferenceColumnTakesOnlyReadableRows(t *testing.T) {
	relations := findingsReferToMessages()
	withheld := recordcommitstest.Reach("s")
	withheld.Kinds = map[recordrelations.Kind]bool{recordrelations.CoordinationKind: true}
	for _, tc := range []struct {
		name, value string
		reach       *recordrelations.Reach
		admitted    bool
	}{
		{"a readable row", "'m-1'", recordcommitstest.Reach("s"), true},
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

func TestOmittedReferenceDoesNotRequireAccessToItsRelation(t *testing.T) {
	h := newRecordsHost(t)
	h.reach.Kinds = map[recordrelations.Kind]bool{recordrelations.CoordinationKind: true}
	_, _, err := h.run("op", findingsReferToMessages(), recordsPath, "INSERT INTO shared_findings(summary, body) VALUES ('s','b')")
	testutil.FailErr(t, "insert without reference", err)
	if applied := h.bench.Effects(recordcommitstest.Findings, ""); len(applied) != 1 {
		t.Fatalf("applied %v", applied)
	}
}
