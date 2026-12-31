package toolexecution

import (
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/confine/admissiontest"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

// The review of a file change accepts the one-time answer about running
// outside the sandbox, and asks for whatever else the change needs.
func TestFileChangeReviewKeepsTheOneTimeExecutionAnswer(t *testing.T) {
	admissiontest.Enable(t)
	contract, ok := toolcontract.Lookup("command")
	if !ok {
		t.Fatal("command contract missing")
	}
	for name, tc := range map[string]struct {
		change func(root string) tools.FileChange
		// unanswered leaves the call's request without an answer.
		unanswered bool
		gates      []api.ApprovalGate
	}{
		"project file": {change: func(root string) tools.FileChange {
			return tools.FileChange{Path: filepath.Join(root, "notes.txt")}
		}},
		"policy file": {gates: []api.ApprovalGate{api.GateAgentPolicyChange}, change: func(root string) tools.FileChange {
			return tools.FileChange{Path: filepath.Join(root, "AGENTS.md")}
		}},
		"outside the folders": {gates: []api.ApprovalGate{api.GateOutsideRootsWrite}, change: func(root string) tools.FileChange {
			return tools.FileChange{Path: filepath.Join(filepath.Dir(root), "elsewhere", "notes.txt")}
		}},
		"no recovery copy": {gates: []api.ApprovalGate{api.GateExplicitApprovalRequest}, change: func(root string) tools.FileChange {
			return tools.FileChange{Path: filepath.Join(root, "notes.txt"), RecoveryLoss: true}
		}},
		"no answer": {unanswered: true, gates: []api.ApprovalGate{api.GateUnobservedChannel}, change: func(root string) tools.FileChange {
			return tools.FileChange{Path: filepath.Join(root, "notes.txt")}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "project")
			store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.yaml"))
			testutil.FailErr(t, "open the approval store", err)
			t.Cleanup(store.Close)
			registry, err := tools.NewCatalogRegistry(approvalCatalog(t))
			testutil.FailErr(t, "registry", err)
			e := NewExecutor(nil, registry, "implement")
			answer := &invariantCheckpointMgr{status: api.CheckpointStatusApproved, result: &hitl.DecisionResult{Approved: true}}
			e.Approvals.checkpointMgr, e.Approvals.approvalGate = answer, settings.NewRuleApprovalGate(store, settingstest.EmptySources())
			call := tools.ToolContext{
				Invocation: tools.Invocation{Contract: contract},
				Identity:   tools.InvocationIdentity{ProjectID: "project", SessionID: "chat", ToolCallID: "call"},
				Source:     tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "root", Path: root, IsPrimary: true}}, ActiveRootID: "root"},
			}
			if tc.unanswered {
				call.Execution.HostExecution = true
			} else {
				args := map[string]any{"command": "true", "capability_request": map[string]any{"host_execution": true}}
				testutil.FailErr(t, "allow the command once", e.Process.preflightExecutionCapability(t.Context(), "command", args, &call))
				if answer.req.Decision == nil {
					t.Fatal("nobody was asked about the command")
				}
			}
			cards := &invariantCheckpointMgr{status: api.CheckpointStatusRejected}
			e.Approvals.checkpointMgr = cards
			stage := freshProgramOwnerContext("command", contract, "stage", "project", "chat", call)
			if tc.unanswered {
				stage.Execution.HostExecution = true
			}
			err = e.Boundary.fileChangeReviewer("command", map[string]any{"command": "true"}, stage)(t.Context(), []tools.FileChange{tc.change(root)})
			if len(tc.gates) == 0 {
				testutil.FailErr(t, "change a project file", err)
				if cards.req.Decision != nil {
					t.Fatalf("asked again: %v", cards.req.Decision.Gates())
				}
				return
			}
			if err == nil || cards.req.Decision == nil || !slices.Equal(cards.req.Decision.Gates(), tc.gates) {
				t.Fatalf("asked for %+v (%v), want %v", cards.req.Decision, err, tc.gates)
			}
		})
	}
}
