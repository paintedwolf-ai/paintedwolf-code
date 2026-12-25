package toolexecution_test

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/admissiontest"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestExecutionReviewHonorsReviewedReasonAndLaterDeny(t *testing.T) {
	for _, scenario := range []struct{ deny, cancel, host, newAsk, missingProducer, sandboxOff bool }{
		{host: true}, {deny: true, host: true}, {cancel: true, host: true}, {newAsk: true, host: true}, {missingProducer: true, host: true},
		{}, {deny: true}, {cancel: true}, {newAsk: true}, {missingProducer: true},
		{sandboxOff: true}, {sandboxOff: true, deny: true}, {sandboxOff: true, cancel: true}, {sandboxOff: true, newAsk: true},
	} {
		name := fmt.Sprintf("deny-during-review-%t", scenario.deny)
		if scenario.cancel {
			name = "cancel-during-review"
		}
		if scenario.newAsk {
			name = "new-ask-during-review"
		}
		if scenario.missingProducer {
			name = "explicit-review-of-missing-producer"
		}
		if scenario.sandboxOff {
			name += "-sandbox-off"
		} else if !scenario.host {
			name += "-confined"
		}
		t.Run(name, func(t *testing.T) {
			admissiontest.Enable(t)
			t.Setenv("LYCAON_SANDBOX", "on")
			t.Setenv("LYCAON_BYPASS_APPROVALS", "0")
			if scenario.sandboxOff {
				t.Setenv("LYCAON_SANDBOX", "off")
			}
			stageApprovals(t, settings.ApprovalEffectAsk)
			root := t.TempDir()
			store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "global.yaml"))
			testutil.FailErr(t, "create policy store", err)
			config := settings.ApprovalConfig{Rules: []settings.ApprovalRule{{Category: settings.ApprovalCategoryTool, Pattern: "command", Effect: settings.ApprovalEffectAsk}}}
			testutil.FailErr(t, "install independent ask", store.PutProject(root, config))
			sources := settingstest.EmptySources()
			if scenario.missingProducer {
				sources.Detections = nil
			}
			approvals := settings.NewRuleApprovalGate(store, sources)
			boundary := sandbox.NewBoundary(fixtureSandboxConfig(), fixtureToolProfiles(t))
			registry := tools.NewDefaultRegistry()
			entered := make(chan struct{}, 1)
			testutil.FailErr(t, "register command", registry.Register("command", func(ctx context.Context, _ map[string]any, tc tools.ToolContext) (string, error) {
				if _, reject := tools.ConfineRequestForSpawn(ctx, tc, nil); reject != nil {
					return "", reject
				}
				entered <- struct{}{}
				return "done", nil
			}))
			executor := toolexecution.NewExecutor(toolexecution.NewApprovalPolicyEngine(toolprofiles.NewProfilePolicyEngine(boundary), approvals), registry, "implement")
			manager := &separateReviewHITL{asyncHITL: asyncHITL{requested: make(chan struct{}, 4)}}
			executor.Approvals.SetCheckpointManager(t.Context(), manager, approvals)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			args := map[string]any{"command": "printf fixture"}
			if scenario.host {
				args["capability_request"] = map[string]any{"host_execution": true}
			}
			go func() {
				_, err := executor.Invoke(ctx, "command", args, tools.ToolContext{
					Identity: tools.InvocationIdentity{SessionID: "task", ToolCallID: "call", Agent: "implement"},
					Source:   tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "root", Path: root, IsPrimary: true}}, ActiveRootID: "root"},
				})
				done <- err
			}()
			select {
			case <-manager.requested:
			case err := <-done:
				t.Fatalf("returned before required review: %v", err)
			case <-ctx.Done():
				t.Fatal("required review never arrived")
			}
			contained := manager.request.ProposedAction.Execution.Contained
			if contained.HostExecution != scenario.host || contained.FSJailed != (!scenario.host && !scenario.sandboxOff) {
				t.Fatalf("review fixture has wrong physical boundary facts: %+v", contained)
			}
			expectedGate := api.GateUserRule
			if scenario.missingProducer {
				expectedGate = api.GateIncompleteFacts
			}
			if manager.request.Decision == nil || !slices.Contains(manager.request.Decision.Gates(), expectedGate) {
				t.Fatalf("review omitted independent ask: %+v", manager.request)
			}
			if len(entered) != 0 {
				t.Fatal("handler entered before review")
			}
			if scenario.deny {
				config.Rules[0].Effect = settings.ApprovalEffectDeny
				testutil.FailErr(t, "install deny during human wait", store.PutProject(root, config))
			}
			if scenario.newAsk {
				config.Rules = append(config.Rules, settings.ApprovalRule{Category: settings.ApprovalCategoryCommand, Pattern: "printf *", Effect: settings.ApprovalEffectAsk})
				testutil.FailErr(t, "add independent command review during wait", store.PutProject(root, config))
			}
			if scenario.cancel {
				cancel()
			} else {
				manager.approve()
			}
			if scenario.newAsk {
				select {
				case <-manager.requested:
				case err := <-done:
					t.Fatalf("new requirement did not reach review: %v", err)
				case <-ctx.Done():
					t.Fatal("new requirement never reached review")
				}
				if len(entered) != 0 || !slices.ContainsFunc(manager.request.ApprovalMatches, func(rule hitl.ApprovalRuleMatch) bool {
					return rule.Category == "command" && rule.Pattern == "printf *"
				}) {
					t.Fatal("new requirement was omitted or dispatched before review")
				}
				manager.approve()
			}
			select {
			case err = <-done:
			case <-manager.requested:
				t.Fatalf("unchanged reviewed reasons requested another approval: decision=%+v matches=%+v", manager.request.Decision, manager.request.ApprovalMatches)
			}
			if scenario.cancel {
				if !errors.Is(err, context.Canceled) || len(entered) != 0 || len(approvals.ListGrants("task")) != 0 {
					t.Fatalf("canceled review retained authority or reached handler: err=%v entered=%d", err, len(entered))
				}
			} else if scenario.deny {
				reject := toolrejection.AsToolReject(err)
				if reject == nil || reject.Code != policycode.ApprovalRuleDenied || len(entered) != 0 {
					t.Fatalf("late deny did not stop handler: err=%v entered=%d", err, len(entered))
				}
			} else {
				testutil.FailErr(t, "execute reviewed action", err)
				if len(entered) != 1 {
					t.Fatal("reviewed action never reached handler")
				}
			}
			if len(manager.requested) != 0 {
				t.Fatal("same reviewed reason requested another approval")
			}
		})
	}
}

// Every new checkpoint requires its own human reply; the first reply must not
// make a later checkpoint automatically approved in the fixture.
type separateReviewHITL struct{ asyncHITL }

func (m *separateReviewHITL) RequestCheckpoint(ctx context.Context, request hitl.CheckpointRequest) (*hitl.CheckpointResponse, error) {
	m.approved.Store(false)
	return m.asyncHITL.RequestCheckpoint(ctx, request)
}

// The real gate owns reviewed-reason coverage; the supplied detection is a
// structured producer fact, not a simulated gate verdict or an OS-boundary claim.
type reviewDetectionSource struct{ matches []hitl.DetectionMatch }

func (s reviewDetectionSource) ActionMatches(action hitl.ProposedAction, _ gate.Posture) []hitl.ActionDetection {
	var out []hitl.ActionDetection
	for _, match := range s.matches {
		detection := hitl.ActionDetection{DetectionMatch: match}
		for i := range action.Invocation.Files {
			detection.Files = append(detection.Files, i)
		}
		out = append(out, detection)
	}
	return out
}

// An approval holds for the rules and the files it named. The severity of a rule
// it named never decides whether another one is asked.
func TestAnAnsweredRuleNeverHidesAnother(t *testing.T) {
	stageApprovals(t, settings.ApprovalEffectAsk)
	root := t.TempDir()
	rule := func(id, level string) hitl.DetectionMatch {
		return hitl.DetectionMatch{PackID: "fixture", RuleID: id, RuleTitle: id, Level: level, Local: true, Tagged: true}
	}
	severe, equal, mild := rule("severe", "critical"), rule("equal", "critical"), rule("mild", "high")
	first := hitl.NativePathTarget{Path: filepath.Join(root, "first"), Write: true}
	second := hitl.NativePathTarget{Path: filepath.Join(root, "second"), Write: true}
	type step struct {
		rules []hitl.DetectionMatch
		files []hitl.NativePathTarget
	}
	for _, tc := range []struct {
		name            string
		approved, later step
		asks            bool
	}{
		{"same rule and file", step{[]hitl.DetectionMatch{severe}, []hitl.NativePathTarget{first}}, step{[]hitl.DetectionMatch{severe}, []hitl.NativePathTarget{first}}, false},
		{"milder rule comes up", step{[]hitl.DetectionMatch{severe}, []hitl.NativePathTarget{first}}, step{[]hitl.DetectionMatch{severe, mild}, []hitl.NativePathTarget{first}}, true},
		{"equal rule comes up", step{[]hitl.DetectionMatch{severe}, []hitl.NativePathTarget{first}}, step{[]hitl.DetectionMatch{severe, equal}, []hitl.NativePathTarget{first}}, true},
		{"one of two named rules remains", step{[]hitl.DetectionMatch{severe, mild}, []hitl.NativePathTarget{first}}, step{[]hitl.DetectionMatch{mild}, []hitl.NativePathTarget{first}}, false},
		{"same rule on another file", step{[]hitl.DetectionMatch{severe}, []hitl.NativePathTarget{first}}, step{[]hitl.DetectionMatch{severe}, []hitl.NativePathTarget{second}}, true},
		{"another name in the project", step{[]hitl.DetectionMatch{severe}, []hitl.NativePathTarget{{Path: "saved", Write: true}}}, step{[]hitl.DetectionMatch{severe}, []hitl.NativePathTarget{{Path: "notes.txt", Write: true}}}, true},
		{"one of two named files remains", step{[]hitl.DetectionMatch{severe}, []hitl.NativePathTarget{first, second}}, step{[]hitl.DetectionMatch{severe}, []hitl.NativePathTarget{second}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "global.yaml"))
			testutil.FailErr(t, "create review policy store", err)
			var matches []hitl.DetectionMatch
			sources := settingstest.EmptySources()
			sources.Detections = func() settings.DetectionSource { return reviewDetectionSource{matches: matches} }
			approvals := settings.NewRuleApprovalGate(store, sources)
			args := map[string]any{"command": "printf fixture"}
			req := confine.Request{Roots: []string{root}}
			call := tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: "task", ToolCallID: "call"}, Invocation: tools.Invocation{ID: "child"}, Effects: tools.InvocationEffects{CanonicalArgs: args}}
			evaluate := func(s step) (hitl.ProposedAction, *hitl.ApprovalResult) {
				t.Helper()
				matches = s.rules
				action := hitl.ProposedAction{
					Scope:      hitl.ActionScope{SessionID: "task", ProjectDir: root},
					Invocation: hitl.ActionInvocation{Tool: "command", Args: args, ActionID: call.EffectActionID(), NativePathTargets: s.files, CurrentActionReview: call.CurrentActionReview(args, req)},
					Execution:  hitl.ActionExecution{Contained: hitl.Contained{FSJailed: true, Egress: hitl.ContainedEgressProxy}},
				}
				if call.CurrentActionReview(args, req) != nil {
					action.Invocation.CurrentActionReview.ActionKey = hitl.ActionKeyForCurrentReview(action)
				}
				result, err := approvals.Evaluate(t.Context(), action)
				testutil.FailErr(t, "evaluate the action", err)
				return action, result
			}
			action, result := evaluate(tc.approved)
			if !result.Required() || len(result.Detections) != len(tc.approved.rules) {
				t.Fatalf("the approval must name every rule: %+v", result)
			}
			call.RecordCurrentActionReview(args, req, action, result)
			if _, result = evaluate(tc.later); result.Required() != tc.asks {
				t.Fatalf("asked again = %t, want %t: %+v", result.Required(), tc.asks, result)
			}
		})
	}
}
