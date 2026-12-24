package shell

import (
	"context"
	"slices"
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

// Naming a row reads it, so a reference to records that need approval asks for
// them before the statement, and only when the statement names the column.
func TestReferenceAsksForTheRecordsItReads(t *testing.T) {
	for name, tc := range map[string]struct {
		sql     string
		answer  error
		asked   []recordrelations.Name
		applied int
	}{
		"approved":     {"INSERT INTO shared_findings(summary, body, ref) VALUES ('s', 'b', 'm-1')", nil, []recordrelations.Name{recordrelations.Messages}, 1},
		"denied":       {"INSERT INTO shared_findings(summary, body, ref) VALUES ('s', 'b', 'm-1')", recordrelations.ErrAskDenied, []recordrelations.Name{recordrelations.Messages}, 0},
		"no reference": {"INSERT INTO shared_findings(summary, body) VALUES ('s', 'b')", nil, nil, 1},
	} {
		t.Run(name, func(t *testing.T) {
			h := newRecordsHost(t)
			var asked []recordrelations.Name
			h.reach.AskKinds = map[recordrelations.Kind]bool{recordrelations.SessionKind: true}
			h.reach.AdmitAsk = func(_ context.Context, _ []recordrelations.Kind, rels []recordrelations.Name) error {
				asked = append(asked, rels...)
				return tc.answer
			}
			_, _, err := h.run("op", findingsReferToMessages(), recordsPath, tc.sql)
			if (err == nil) != (tc.applied == 1) || !slices.Equal(asked, tc.asked) || len(h.bench.Effects(recordcommitstest.Findings, "")) != tc.applied {
				t.Fatalf("asked %v, applied %v, err %v", asked, h.bench.Effects(recordcommitstest.Findings, ""), err)
			}
		})
	}
}
