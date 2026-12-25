package app

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/app/boards"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolhost"
	"github.com/lycaon/lycaon/internal/tools"
)

var errNoLedger = errors.New("the evidence cannot be read")

// sessionLedgers is what each session has observed.
type sessionLedgers map[string]evidence.Ledger

func (l sessionLedgers) LoadLedger(_ context.Context, session string) (evidence.Ledger, error) {
	ledger, ok := l[session]
	if !ok {
		return evidence.Ledger{}, errNoLedger
	}
	return ledger, nil
}

// A finding written as a row is judged by what its own author has observed. What
// a sibling has seen does not count, and evidence that cannot be read decides
// nothing about the finding.
func TestAFindingRowIsJudgedByItsAuthorsEvidence(t *testing.T) {
	b := &serveBuilder{boards: &boards.Runtime{Grounding: &toolhost.GroundingService{Ledger: sessionLedgers{
		"reader": {
			Handles: map[string]evidence.Record{"read#1": {
				Handle: "read#1", Kind: "read", Shape: evidence.ShapeFileRegion, Path: "src/handler.go",
				Body: []string{"10\tfunc handle() {}"}, LineRanges: []evidence.LineRange{{Start: 10, End: 10}},
			}},
			ByPath: map[string][]string{"src/handler.go": {"read#1"}},
		},
		"sibling": {},
	}}}}
	root := t.TempDir()
	prepare := func(session string) ([]json.RawMessage, error) {
		return b.findingRowPreparer(tools.ToolContext{
			Identity: tools.InvocationIdentity{SessionID: session, RootSessionID: "chat", WorkerJobID: "job-" + session},
			Source:   tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "main", Path: root}}},
		}).Prepare(t.Context(), recordcommits.Commit{}, []recordrelations.WriteRequest{{
			Relation: recordrelations.SharedFindings, Position: 3,
			Values: map[string]any{"summary": "The handler returns 404.", "ref": "src/handler.go:10"},
		}})
	}

	rows, err := prepare("reader")
	testutil.FailErr(t, "prepare the finding of the session that read the file", err)
	var row struct {
		RootSession string `json:"root_session"`
		Author      string `json:"author"`
	}
	testutil.FailErr(t, "decode the prepared finding", json.Unmarshal(rows[0], &row))
	if row.RootSession != "chat" || row.Author != "job-reader" {
		t.Errorf("the finding belongs to %+v", row)
	}

	var refused *recordrelations.RequestRefusedError
	if _, err := prepare("sibling"); !errors.As(err, &refused) || refused.Code != policycode.FindingUngrounded || refused.Position != 3 {
		t.Errorf("a finding about what only a sibling read: %v", err)
	}
	refused = nil
	if _, err := prepare("unreadable"); !errors.Is(err, errNoLedger) || errors.As(err, &refused) {
		t.Errorf("a finding without readable evidence: %v", err)
	}
}
