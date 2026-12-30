package sandbox

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestRecordGrantsSurviveProfileChanges(t *testing.T) {
	load := func(declaration string) ToolProfile {
		t.Helper()
		p, err := ParseToolProfile([]byte("id: reader\ntools: {command: true, wait: true}\nwait_conditions: [http_ready]\n"+declaration), nil)
		testutil.FailErr(t, "load reader", err)
		return cloneToolProfiles([]ToolProfile{p})[0]
	}
	for _, tc := range []struct {
		name, pinned, live string
		session, root      bool
	}{
		{"omitted", "", "", true, true},
		{"empty pin", "records: []", "", false, false},
		{"empty live", "", "records: []", false, false},
		{"subset", "records: [session]", "", true, false},
		{"disjoint", "records: [session]", "records: [root]", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			current := load(tc.pinned)
			b := NewBoundary(Config{}, nil)
			b.SetProfileSource(func(context.Context, string) []ToolProfile { return []ToolProfile{current} })
			ctx, err := b.WithToolProfileSnapshot(WithSessionID(t.Context(), "child"), current.ID)
			testutil.FailErr(t, "pin child profile", err)
			if len(current.Records) > 0 {
				current.Records[0] = recordrelations.RootKind
			}
			current = load(tc.live)
			reach, ok := b.ProfileRecordsReach(ctx, "child", current.ID, recordrelations.CommandScopeUnscoped, recordrelations.Topology{IsWorker: true, WorkerID: "w"})
			if !ok {
				t.Fatal("lost the child profile")
			}
			for _, check := range []struct {
				table      string
				root, want bool
			}{
				{"observations", false, tc.session},
				{"source_changes", true, tc.root},
				{"endpoint_readiness", false, tc.session || tc.root},
			} {
				if got, _ := reach.CanReadObject(check.table, check.root); got != check.want {
					t.Errorf("%s readable = %t, want %t", check.table, got, check.want)
				}
			}
		})
	}
}
