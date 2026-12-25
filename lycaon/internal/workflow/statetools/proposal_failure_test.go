package statetools

import (
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/workflow/catalog"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/inputs"
	"github.com/lycaon/lycaon/internal/workflow/lifecycle"
	workflowpersistence "github.com/lycaon/lycaon/internal/workflow/persistence"
)

// The refusal tells the agent to wait for the person to start the proposed
// workflow, so it may only follow a proposal that is stored.
func TestStateStartReportsAProposalItCouldNotRecord(t *testing.T) {
	overlay, err := workflowdef.RegistryFromDirs("")
	testutil.FailErr(t, "load workflows", err)
	for failure, reading := range map[string]bool{"reading": true, "storing": false} {
		t.Run(failure, func(t *testing.T) {
			root := t.TempDir()
			database := testdbfixture.Open(t, "proposal.db")
			testdbseed.InsertSession(t, database, "session", testdbseed.DefaultProjectID)
			reg := tools.NewDefaultRegistry()
			testutil.FailErr(t, "register state tools", RegisterStateTools(reg, StateToolDeps{
				Resolver: &catalog.Resolver{Overlay: overlay}, Starts: &lifecycle.Admission{}, Sessions: startSessions{root},
				Scaffold: &inputs.Scaffold{Store: workflowpersistence.NewSessionScaffoldSQLStore(database)},
			}))
			propose := func() error {
				_, err := reg.Run(t.Context(), "state_start", map[string]any{"workflow_id": "plan", "workflow_version": "1.0.1"}, tools.ToolContext{
					Identity: tools.InvocationIdentity{SessionID: "session"},
					Source:   tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "root", Path: root, IsPrimary: true}}},
				})
				return err
			}
			var reject *toolrejection.ToolReject
			if err := propose(); !errors.As(err, &reject) || reject.Code != policycode.WorkflowStartRequiresHumanApproval {
				t.Fatalf("recorded proposal = %v, want the approval refusal", err)
			}
			restore := testdbfixture.RejectScaffoldChange(t, database, reading)
			defer restore()
			if err := propose(); err == nil || errors.As(err, &reject) {
				t.Fatalf("unrecorded proposal = %v, want the failure", err)
			}
		})
	}
}
