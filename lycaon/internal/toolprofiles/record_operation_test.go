package toolprofiles_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/platform"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolprofiles"
)

func TestReservationGrantOnlyAppliesToItsRow(t *testing.T) {
	const op = "path_reservations.reserve"
	const tool = "handoff_reserve"
	row := &hitl.RowOperation{ReleasedTools: []string{tool, "handoff_init"}}
	for _, tc := range []struct {
		name      string
		row       *hitl.RowOperation
		deny      string
		noRecords bool
		allowed   bool
	}{
		{name: op, row: row, allowed: true},
		{name: op, row: &hitl.RowOperation{}, allowed: true},
		{name: op},
		{name: tool},
		{name: "path_reservations.release", row: row},
		{name: op, row: row, deny: tool},
		{name: op, row: row, deny: "handoff_init"},
		{name: op, row: row, noRecords: true},
	} {
		p := sandbox.ToolProfile{ID: "fixture", Tools: map[string]bool{"command": true}, RecordWriteOperations: []string{op}}
		if tc.deny != "" {
			p.DenyTools = []string{tc.deny}
		}
		if tc.noRecords {
			p.Records = []recordrelations.Kind{recordrelations.SessionKind}
		}
		policy := toolprofiles.NewProfilePolicyEngine(sandbox.NewBoundary(sandbox.Config{}, []sandbox.ToolProfile{p}))
		d, err := policy.Evaluate(t.Context(), platform.PolicyContext{SessionID: "session", ProfileID: p.ID, ToolName: tc.name, Row: tc.row})
		testutil.FailErr(t, "evaluate reservation", err)
		if d.Allowed != tc.allowed || d.Blocked == tc.allowed {
			t.Errorf("%+v: got %+v", tc, d)
		}
	}
}
