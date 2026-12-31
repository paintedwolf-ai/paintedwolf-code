package toolprofiles_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/platform"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolprofiles"
)

func TestReservationGrantOnlyAppliesToItsRow(t *testing.T) {
	const op = "path_reservations.reserve"
	const tool = toolcontract.ToolHandoffReserve
	for _, tc := range []struct {
		tool, operation string
		deny            bool
		noRecords       bool
		allowed         bool
	}{
		{tool, op, false, false, true},
		{tool, "", false, false, false},
		{tool, "path_reservations.release", false, false, false},
		{toolcontract.ToolHandoffRelease, op, false, false, false},
		{tool, op, true, false, false},
		{tool, op, false, true, false},
	} {
		p := sandbox.ToolProfile{ID: "fixture", Tools: map[string]bool{"command": true}, RecordWriteOperations: []string{op}}
		if tc.deny {
			p.DenyTools = []string{tool}
		}
		if tc.noRecords {
			p.Records = []recordrelations.Kind{recordrelations.SessionKind}
		}
		policy := toolprofiles.NewProfilePolicyEngine(sandbox.NewBoundary(sandbox.Config{}, []sandbox.ToolProfile{p}))
		eval := platform.PolicyContext{SessionID: "session", ProfileID: p.ID, ToolName: tc.tool, RecordWriteOperation: tc.operation}
		d, err := policy.Evaluate(t.Context(), eval)
		testutil.FailErr(t, "evaluate reservation", err)
		if d.Allowed != tc.allowed || d.Blocked == tc.allowed {
			t.Errorf("%+v: got %+v", tc, d)
		}
	}
}
