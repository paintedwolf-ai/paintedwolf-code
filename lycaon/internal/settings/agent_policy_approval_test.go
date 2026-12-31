package settings_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/platform"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

// agentPolicyGate evaluates at one posture for a project with a skill and
// nested instructions.
func agentPolicyGate(t *testing.T, posture gate.Posture) (hitl.ApprovalGate, string) {
	t.Helper()
	stageBundledApprovalsYAML(t, "approval_posture: "+string(posture)+"\nrules:\n")
	store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "global.yaml"))
	testutil.FailErr(t, "approval store", err)
	project := t.TempDir()
	testutil.FailErr(t, "create overlay", os.MkdirAll(filepath.Join(project, settingsoverlay.DirName()), 0o700))
	return settings.NewRuleApprovalGate(store, settingstest.EmptySources()), project
}

func agentPolicyWrite(t *testing.T, project, rel string) hitl.ProposedAction {
	t.Helper()
	path := filepath.Join(project, filepath.FromSlash(rel))
	target, ok := hitl.AgentPolicyTargetFor(path, project)
	if !ok {
		t.Fatalf("%s is not agent policy", rel)
	}
	return hitl.ProposedAction{
		Invocation: hitl.ActionInvocation{
			Tool:  "write",
			Files: []string{path},
		},
		Scope: hitl.ActionScope{
			ProjectID:  "project",
			ProjectDir: project,
			SessionID:  "task",
		},
		Mutations: hitl.ActionMutations{
			AgentPolicy: []hitl.AgentPolicyTarget{target},
			FileChanges: []api.ApprovalFileChange{{Path: path, Operation: "write", After: "changed"}},
		},
	}
}

func asksAgentPolicy(result *hitl.ApprovalResult) bool {
	return result != nil && result.Required() && slices.Contains(result.Decision.Gates(), api.GateAgentPolicyChange)
}

func TestAgentPolicyFollowsThePosture(t *testing.T) {
	for _, tc := range []struct {
		posture gate.Posture
		asks    bool
	}{
		{gate.PostureLight, false},
		{gate.PostureBalanced, true},
		{gate.PostureStrict, true},
	} {
		t.Run(string(tc.posture), func(t *testing.T) {
			approvalGate, project := agentPolicyGate(t, tc.posture)
			result, err := approvalGate.Evaluate(t.Context(), agentPolicyWrite(t, project, "AGENTS.md"))
			testutil.FailErr(t, "evaluate", err)
			if asksAgentPolicy(result) != tc.asks {
				t.Fatalf("%s asks=%v, want %v: %+v", tc.posture, asksAgentPolicy(result), tc.asks, result)
			}
			if result.Denied {
				t.Fatalf("agent policy was refused: %+v", result)
			}
		})
	}
}

// Approvals switched off ask nothing; confinement still holds the floor.
func TestAgentPolicyIsSilentWithApprovalsOff(t *testing.T) {
	approvalGate, project := neverAskGate(t, true)
	testutil.FailErr(t, "create overlay", os.MkdirAll(filepath.Join(project, settingsoverlay.DirName()), 0o700))
	for _, off := range []hitl.ApprovalGate{approvalGate, settings.NewBypassApprovalGate()} {
		result, err := off.Evaluate(t.Context(), agentPolicyWrite(t, project, "AGENTS.md"))
		testutil.FailErr(t, "evaluate", err)
		if result.Required() || result.Denied {
			t.Fatalf("approvals off still stopped agent policy: %+v", result)
		}
	}
}

// The card faces a chat lease at every posture and never offers quiet.
func TestAgentPolicyOffersATaskLeaseAndNoQuiet(t *testing.T) {
	for _, posture := range []gate.Posture{gate.PostureBalanced, gate.PostureStrict} {
		t.Run(string(posture), func(t *testing.T) {
			approvalGate, project := agentPolicyGate(t, posture)
			action := agentPolicyWrite(t, project, "AGENTS.md")
			result, err := approvalGate.Evaluate(t.Context(), action)
			testutil.FailErr(t, "evaluate", err)
			offers, offerErr := approvalGate.GrantOffers(action, result)
			testutil.FailErr(t, "build approval offers", offerErr)
			task := slices.IndexFunc(offers, func(o hitl.ApprovalGrantOffer) bool {
				return o.Rung == hitl.ApprovalRungChat && !o.Disabled
			})
			if task < 0 {
				t.Fatalf("no enabled chat lease among %+v", offers)
			}
			for _, offer := range offers {
				if !offer.Disabled && offer.Scope != hitl.ApprovalGrantScopeChat {
					t.Errorf("offer %s outlives the task", offer.ID)
				}
			}
			if len(hitl.QuietOptions(action, result.Decision, nil, nil)) != 0 {
				t.Fatal("agent policy offered quiet")
			}
			plan, err := hitl.CompileCheckpointApprovalPlan(hitl.CheckpointRequest{
				Kind: api.CheckpointKindToolApproval, ProposedAction: &action, Decision: result.Decision,
				GrantOffers: offers, SessionID: "task",
			})
			testutil.FailErr(t, "compile plan", err)
			face := slices.IndexFunc(plan.Options, func(o hitl.ApprovalOption) bool { return o.ID == plan.RecommendedOptionID })
			if face < 0 || plan.Options[face].Rung != hitl.ApprovalRungChat {
				t.Fatalf("%s face = %+v, want the chat lease", posture, plan.Options)
			}
		})
	}
}

// A Balanced chat lease covers its trust surface for the rest of the chat,
// never another surface; a Strict lease covers only its files.
func TestAgentPolicyLeaseCoversItsSubject(t *testing.T) {
	for _, tc := range []struct {
		posture   gate.Posture
		sameFile  bool
		sameKind  bool
		otherKind bool
	}{
		{gate.PostureBalanced, true, true, false},
		{gate.PostureStrict, true, false, false},
	} {
		t.Run(string(tc.posture), func(t *testing.T) {
			approvalGate, project := agentPolicyGate(t, tc.posture)
			first := agentPolicyWrite(t, project, "AGENTS.md")
			result, err := approvalGate.Evaluate(t.Context(), first)
			testutil.FailErr(t, "evaluate first", err)
			var lease *hitl.ApprovalGrantOffer
			offers, offerErr := approvalGate.GrantOffers(first, result)
			testutil.FailErr(t, "build approval offers", offerErr)
			for _, offer := range offers {
				if offer.Rung == hitl.ApprovalRungChat && !offer.Disabled {
					lease = &offer
				}
			}
			if lease == nil {
				t.Fatal("no chat lease offered")
			}
			created, err := approvalGate.ApplyGrant(lease.Grant)
			testutil.FailErr(t, "apply lease", err)
			if !created {
				t.Fatal("chat lease was not installed")
			}
			for rel, covered := range map[string]bool{
				"AGENTS.md":                           tc.sameFile,
				"pkg/deep/AGENTS.md":                  tc.sameKind,
				".paintedwolf/skills/review/SKILL.md": tc.otherKind,
			} {
				result, err := approvalGate.Evaluate(t.Context(), agentPolicyWrite(t, project, rel))
				testutil.FailErr(t, "evaluate "+rel, err)
				if asksAgentPolicy(result) == covered {
					t.Errorf("%s: lease covered=%v, asked=%v", rel, covered, asksAgentPolicy(result))
				}
			}
		})
	}
}

type allowAllPolicyEngine struct{}

func (allowAllPolicyEngine) Evaluate(context.Context, platform.PolicyContext) (*platform.PolicyDecision, error) {
	return &platform.PolicyDecision{Allowed: true}, nil
}

type recordingAgentPolicyGate struct {
	hitl.ApprovalGate
	lastAction hitl.ProposedAction
	lastResult *hitl.ApprovalResult
	calls      int
}

func (g *recordingAgentPolicyGate) Evaluate(ctx context.Context, action hitl.ProposedAction) (*hitl.ApprovalResult, error) {
	g.calls++
	g.lastAction = action
	res, err := g.ApprovalGate.Evaluate(ctx, action)
	g.lastResult = res
	return res, err
}

func TestIndexOnlyInstructionChangeDoesNotEditInstructions(t *testing.T) {
	approvalGate, project := agentPolicyGate(t, gate.PostureStrict)
	recGate := &recordingAgentPolicyGate{ApprovalGate: approvalGate}
	agentsPath := filepath.Join(project, "AGENTS.md")

	registry := tools.NewDefaultRegistry()
	testutil.FailErr(t, "register git_restore", registry.Register("git_restore", func(ctx context.Context, args map[string]any, tc tools.ToolContext) (string, error) {
		target, _ := args["target"].(string)
		return "reviewed", tc.ReviewFileChanges(ctx, tools.FileChange{
			Path: agentsPath,
			Preview: api.ApprovalFileChange{
				Path:      "AGENTS.md",
				Target:    target,
				Operation: "write",
				Before:    "before",
				After:     "after",
			},
		})
	}))

	executor := toolexecution.NewExecutor(allowAllPolicyEngine{}, registry, "implement")
	executor.Approvals.SetCheckpointManager(t.Context(), nil, recGate)

	tc := tools.ToolContext{
		Source: tools.InvocationSource{
			Roots:               []projectroot.RootRef{{ID: "root", Path: project, IsPrimary: true}},
			ActiveRootID:        "root",
			SourceWorkspaceKind: api.SourceWorkspaceKindProject,
		},
		Identity: tools.InvocationIdentity{
			ProjectID:  "project",
			SessionID:  "task",
			ToolCallID: "call-index-vs-worktree",
			Agent:      "implement",
		},
	}

	// Isolated index-only change to AGENTS.md must not classify as an instruction edit.
	out, err := executor.Invoke(t.Context(), "git_restore", map[string]any{"target": tools.FileChangeTargetIndex}, tc)
	testutil.FailErr(t, "invoke index-only change", err)
	if out != "reviewed" {
		t.Fatalf("index-only output = %q, want reviewed", out)
	}
	if recGate.calls != 1 {
		t.Fatalf("index-only gate evaluations = %d, want 1", recGate.calls)
	}
	if len(recGate.lastAction.Mutations.AgentPolicy) != 0 {
		t.Fatalf("index-only change classified AgentPolicy = %+v, want none", recGate.lastAction.Mutations.AgentPolicy)
	}
	if asksAgentPolicy(recGate.lastResult) {
		t.Fatalf("index-only change asked %s: %+v", api.GateAgentPolicyChange, recGate.lastResult)
	}

	// A worktree change to the same AGENTS.md is an instruction edit and asks for approval.
	_, err = executor.Invoke(t.Context(), "git_restore", map[string]any{"target": ""}, tc)
	if err == nil {
		t.Fatal("worktree change to AGENTS.md completed without requiring approval")
	}
	if recGate.calls != 2 {
		t.Fatalf("worktree gate evaluations = %d, want 2", recGate.calls)
	}
	if len(recGate.lastAction.Mutations.AgentPolicy) != 1 {
		t.Fatalf("worktree change AgentPolicy = %+v, want 1 target", recGate.lastAction.Mutations.AgentPolicy)
	}
	if !asksAgentPolicy(recGate.lastResult) {
		t.Fatalf("worktree change did not ask %s: %+v", api.GateAgentPolicyChange, recGate.lastResult)
	}
}
