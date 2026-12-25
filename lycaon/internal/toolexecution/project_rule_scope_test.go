package toolexecution

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/recordaccess"
	"github.com/lycaon/lycaon/pkg/api"
)

// deniedKinds keeps the record kinds that the rules denied.
type deniedKinds struct {
	kinds map[recordrelations.Kind]bool
}

func (d *deniedKinds) RecordsReach(_ context.Context, _, _ string, denied, _ map[recordrelations.Kind]bool, _ recordrelations.Topology) (recordrelations.Reach, bool) {
	d.kinds = denied
	return recordrelations.Reach{}, true
}

// Whatever an action of a call is asked for, the rules in the project's own
// file judge it.
func TestAProjectsOwnRulesJudgeEveryActionOfACall(t *testing.T) {
	contract, ok := toolcontract.Lookup("command")
	if !ok {
		t.Fatal("command contract missing")
	}
	root := shortTempDir(t)
	path := settingsoverlay.ProjectOverlayPath(root, settingsoverlay.BasenameApprovals)
	testutil.FailErr(t, "make the project's settings folder", os.MkdirAll(filepath.Dir(path), 0o700))
	testutil.FailErr(t, "write the project's rules", os.WriteFile(path, []byte(
		"rules:\n  - category: tool\n    pattern: command\n    effect: deny\n  - category: records\n    pattern: root\n    effect: deny\n"), 0o600))
	store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.yaml"))
	testutil.FailErr(t, "open the device's rules", err)
	t.Cleanup(func() { testutil.FailErr(t, "close the device's rules", store.Close()) })
	rules := settings.NewRuleApprovalGate(store, settingstest.EmptySources())

	tc := tools.ToolContext{
		Invocation: tools.Invocation{Contract: contract},
		Identity:   tools.InvocationIdentity{ProjectID: "project", SessionID: "chat", ToolCallID: "call-1"},
		Host:       tools.InvocationHost{RecordsApprovalGate: rules},
		Source:     tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "root", Path: root, IsPrimary: true}}, ActiveRootID: "root"},
	}
	args := map[string]any{"command": "true"}
	judged := func(t *testing.T, action hitl.ProposedAction) bool {
		result, err := rules.Evaluate(t.Context(), action)
		testutil.FailErr(t, "judge the action", err)
		return result.Denied
	}
	refused := func(err error) bool {
		var reject *toolrejection.ToolReject
		return errors.As(err, &reject) && reject.Code == policycode.ApprovalRuleDenied
	}
	for name, denied := range map[string]func(*testing.T, *Executor, *invariantCheckpointMgr) bool{
		"records": func(t *testing.T, _ *Executor, _ *invariantCheckpointMgr) bool {
			var seen deniedKinds
			_, err := recordaccess.Reach(t.Context(), tc, &seen)
			testutil.FailErr(t, "decide the records", err)
			return seen.kinds[recordrelations.RootKind]
		},
		"card for records": func(t *testing.T, e *Executor, cards *invariantCheckpointMgr) bool {
			err := e.Approvals.ApproveRecordsKinds(t.Context(), tc, []recordrelations.Kind{recordrelations.RootKind}, nil)
			if cards.req.ProposedAction == nil {
				t.Fatalf("no card was raised: %v", err)
			}
			return judged(t, *cards.req.ProposedAction)
		},
		"card for the call": func(t *testing.T, e *Executor, cards *invariantCheckpointMgr) bool {
			call := tc
			_, err := e.Approvals.awaitApproval(t.Context(), "command", args, &call, &hitl.ApprovalResult{Decision: &gate.Decision{Primary: api.GateUserRule}}, confine.Request{})
			if cards.req.ProposedAction == nil {
				t.Fatalf("no card was raised: %v", err)
			}
			return judged(t, *cards.req.ProposedAction)
		},
		"read outside the folder": func(t *testing.T, e *Executor, _ *invariantCheckpointMgr) bool {
			_, err := e.Boundary.reviewOutsideRead(t.Context(), tc, map[string]any{"command": "< input.txt"}, filepath.Join(root, "input.txt"))
			return refused(err)
		},
		"file change": func(t *testing.T, e *Executor, _ *invariantCheckpointMgr) bool {
			return refused(e.Boundary.fileChangeReviewer("command", args, tc)(t.Context(), []tools.FileChange{{Path: filepath.Join(root, "notes.txt")}}))
		},
		"socket": func(t *testing.T, _ *Executor, _ *invariantCheckpointMgr) bool {
			return judged(t, socketCapabilityProposedAction("command", args, tc, nil, confine.Request{}))
		},
		"network address": func(t *testing.T, _ *Executor, _ *invariantCheckpointMgr) bool {
			action, _ := DirectIPReview("command", args, tc, nil, nil)
			return judged(t, action)
		},
	} {
		t.Run(name, func(t *testing.T) {
			registry, err := tools.NewCatalogRegistry(approvalCatalog(t))
			testutil.FailErr(t, "registry", err)
			e := NewExecutor(nil, registry, "implement")
			cards := &invariantCheckpointMgr{status: hitl.DecisionStatusRejected}
			e.Approvals.checkpointMgr, e.Approvals.approvalGate = cards, rules
			if !denied(t, e, cards) {
				t.Error("the project's rule does not count")
			}
		})
	}
}
