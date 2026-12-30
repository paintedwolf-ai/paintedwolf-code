package prompts_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolsurface"
)

func TestReaderAndExecutionAgreeOnRecordGrants(t *testing.T) {
	for _, declaration := range []string{"", "records: []", "records: [session]", "records: [root]"} {
		t.Run(declaration, func(t *testing.T) {
			profile, err := sandbox.ParseToolProfile([]byte("id: reader\ntools: {command: true, wait: true}\nwait_conditions: [http_ready]\ncommand_effects: [read_only]\n"+declaration), nil)
			testutil.FailErr(t, "load reader profile", err)
			profiles := []sandbox.ToolProfile{profile}
			offered := []string{"command"}
			reader, err := prompts.NewReader(prompts.HostFacts{Profiles: profiles, RootCount: 1, FolderDatabase: true, RecordsDatabase: recordrelations.QuotedOperand(recordrelations.DefaultNamespace, recordrelations.RecordsName)}, prompts.TurnProjection{
				ProfileID: profile.ID, Plan: toolsurface.Compile(offered, nil), Offered: offered,
			})
			testutil.FailErr(t, "build prompt reader", err)
			reach, ok := sandbox.NewBoundary(sandbox.Config{}, profiles).ProfileRecordsReach(t.Context(), "child", profile.ID, recordrelations.CommandScopeUnscoped, recordrelations.Topology{IsWorker: true})
			if !ok || !reader.CanReachProgram("sqlite3") {
				t.Fatal("expected the database program to be available")
			}
			for name, root := range map[recordrelations.Name]bool{"observations": false, "source_changes": true, "endpoint_readiness": false} {
				want, _ := reach.CanReadObject(string(name), root)
				if got := reader.CanQueryTable(string(name)); got != want {
					t.Errorf("%s prompt access = %t, execution = %t", name, got, want)
				}
			}
		})
	}
}
