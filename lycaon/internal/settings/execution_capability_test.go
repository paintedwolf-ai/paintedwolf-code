package settings

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestTaskExecutionPermissionCoversDifferentCommandsAndRevokes(t *testing.T) {
	approvals := ladderGate(t)
	action := hitl.ProposedAction{
		Invocation: hitl.ActionInvocation{
			Tool: "command",
			Args: map[string]any{"command": "sudo -n id"},
		},
		Scope: hitl.ActionScope{
			SessionID: "task",
			ProjectID: "project",
		},
		Execution: hitl.ActionExecution{
			Contained: hitl.Contained{HostExecution: true},
		},
	}
	decision := &gate.Decision{Posture: gate.PostureBalanced, Primary: api.GateUnobservedChannel, ReasonKey: "unobserved_channel:host_execution", Cited: []gate.Fact{{Gate: api.GateUnobservedChannel, Key: "boundary.execution", Value: "host_execution", Source: "host"}}}
	offers, offerErr := approvals.GrantOffers(action, &hitl.ApprovalResult{Decision: decision})
	testutil.FailErr(t, "build approval offers", offerErr)
	if len(offers) != 3 {
		t.Fatalf("expected existing day/task/disabled project ladder: %+v", offers)
	}
	task := offers[1]
	if task.Rung != hitl.ApprovalRungChat || task.Disabled || task.Grant.Predicate.Category != hitl.ApprovalGrantCategoryExecutionCapability || len(task.Grant.ExactActionSet) != 0 {
		t.Fatalf("not task-wide capability: %+v", task)
	}

	options := []hitl.ApprovalOption{hitl.CurrentActionOption()}
	for _, offer := range offers {
		options = append(options, hitl.GrantOption(offer))
	}
	primary, cited, reasons := hitl.PresentDecision(decision)
	plan, err := hitl.NewApprovalPlan(action, hitl.ApprovalStagePreSpawn, hitl.ApprovalSubject{Kind: hitl.ApprovalSubjectHostExecution, Title: hitl.HostExecutionTitle, Targets: []hitl.ApprovalTarget{{Kind: "host_execution", Label: "sudo -n id"}}}, hitl.ApprovalPresentation{Action: hitl.HostExecutionTitle, Impact: hitl.HostExecutionWhat, Gate: primary, Cited: cited}, reasons, options, hitl.FaceContext{})
	testutil.FailErr(t, "build balanced approval plan", err)
	if plan.RecommendedOptionID != task.ID {
		t.Fatalf("balanced primary %s is not task permission %s", plan.RecommendedOptionID, task.ID)
	}
	if !offers[2].Disabled {
		t.Fatal("project permission offered")
	}
	_, err = approvals.ApplyGrant(task.Grant)
	testutil.FailErr(t, "install task permission", err)
	for i := range 15 {
		action.Invocation.Args = map[string]any{"command": fmt.Sprintf("sudo -n example-operation-%d", i)}
		if !approvals.executionCapabilityCovers(action) {
			t.Fatalf("command %d asks again", i)
		}
		facts, _, _ := approvals.factsForAction(action, ApprovalConfig{}, ApprovalRuleLayers{})
		if facts.Leased || facts.LeasedExact {
			t.Fatal("capability suppressed unrelated policy")
		}
		verdict, nextDecision := gate.Evaluate(facts, gate.PostureBalanced)
		if verdict != gate.Silent {
			t.Fatalf("command %d asks again: %+v", i, nextDecision)
		}

		if !facts.ExecutionCapabilityLeased {
			t.Fatal("task permission absent from gate facts")
		}
	}
	facts, _, _ := approvals.factsForAction(action, ApprovalConfig{}, ApprovalRuleLayers{})
	facts.UserRules = []gate.UserRule{{Category: "tool", Pattern: "command", Subject: "command"}}
	verdict, independent := gate.Evaluate(facts, gate.PostureBalanced)
	if verdict != gate.Ask || independent.Primary != api.GateUserRule {
		t.Fatalf("task capability suppressed independent rule: %+v", independent)
	}
	foreign := action
	foreign.Scope.SessionID = "other"
	if approvals.executionCapabilityCovers(foreign) {
		t.Fatal("permission crossed tasks")
	}
	foreign = action
	foreign.Execution.Contained = hitl.Contained{ProcessControl: true}
	if approvals.executionCapabilityCovers(foreign) {
		t.Fatal("permission changed capability")
	}
	foreign = action
	foreign.Execution.Contained = hitl.Contained{CredentialStore: true}
	if approvals.executionCapabilityCovers(foreign) {
		t.Fatal("permission changed capability to credential_store")
	}
	approvals.grants.revoke(task.Grant.ID)
	if approvals.executionCapabilityCovers(action) {
		t.Fatal("revoked permission covers action")
	}
	expired := task.Grant
	past := time.Now().Add(-time.Minute)
	expired.ExpiresAt = &past
	approvals.grants.put(expired)
	if approvals.executionCapabilityCovers(action) {
		t.Fatal("expired permission covers action")
	}
}

func TestExecutionCapabilityCannotBecomeDurablePolicy(t *testing.T) {
	approvals := ladderGate(t)
	grant := hitl.ApprovalGrant{ID: "invalid", Scope: hitl.ApprovalGrantScopeDevice, ChatSessionID: "task", Predicate: hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategoryExecutionCapability, Pattern: "host_execution"}}
	if _, err := approvals.ApplyGrant(grant); err == nil {
		t.Fatal("accepted durable execution permission")
	}
	if allowedPolicyCategories[ApprovalCategory(hitl.ApprovalGrantCategoryExecutionCapability)] || allowedDurableGrantCategories[ApprovalCategory(hitl.ApprovalGrantCategoryExecutionCapability)] {
		t.Fatal("task permission became authorable durable policy")
	}
}

// Approval to control processes also answers a listing of the host's
// processes, and nothing else answers for a wider permission.
func TestProcessControlAlsoAnswersAListing(t *testing.T) {
	listing := hitl.ActionExecution{ProcessAccess: gate.ProcessAccessList}
	signal := hitl.ActionExecution{ProcessAccess: gate.ProcessAccessSignal}
	control := hitl.ActionExecution{Contained: hitl.Contained{ProcessControl: true}}
	for _, tc := range []struct {
		held   hitl.ExecutionCapability
		asked  hitl.ActionExecution
		covers bool
	}{
		{hitl.ExecutionCapabilityProcessControl, listing, true},
		{hitl.ExecutionCapabilityProcessList, listing, true},
		{hitl.ExecutionCapabilityCredentialStore, listing, false},
		{hitl.ExecutionCapabilityProcessList, control, false},
		{hitl.ExecutionCapabilityProcessControl, signal, false},
		{hitl.ExecutionCapabilityProcessList, signal, false},
	} {
		action := hitl.ProposedAction{Invocation: hitl.ActionInvocation{Tool: "command"}, Scope: hitl.ActionScope{SessionID: "chat"}, Execution: tc.asked}
		approvals := ladderGate(t)
		approvals.grants.put(hitl.ApprovalGrant{ID: "grant", Scope: hitl.ApprovalGrantScopeChat, ChatSessionID: "chat",
			Predicate: hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategoryExecutionCapability, Pattern: string(tc.held)}})
		if got := approvals.executionCapabilityCovers(action); got != tc.covers {
			t.Errorf("a chat grant of %s covers %+v: %t", tc.held, tc.asked, got)
		}
		action.Execution.AuthorizedExecutionCapabilities = []string{string(tc.held)}
		if got := ladderGate(t).executionCapabilityCovers(action); got != tc.covers {
			t.Errorf("an approved call with %s covers %+v: %t", tc.held, tc.asked, got)
		}
	}
}

// Leaving the sandbox while a path rule denies something is asked about, also
// with approvals turned off and after an approval whose card did not name the
// rule. It is asked once for the same rules.
func TestLeavingTheSandboxAsksAboutRulesItsApprovalDidNotName(t *testing.T) {
	sets := map[string][]string{"none": nil, "one": {"notes.txt"}, "two": {"keys/**", "notes.txt"}}
	for _, neverAsk := range []bool{false, true} {
		for approved, named := range sets {
			for now, unheld := range sets {
				t.Run(fmt.Sprintf("approvals off %v, approved with %s, now %s", neverAsk, approved, now), func(t *testing.T) {
					approvals := ladderGate(t)
					testutil.FailErr(t, "configure approvals", approvals.store.PutGlobal(ApprovalConfig{Posture: gate.PostureBalanced, NeverAsk: &neverAsk}))
					action := hitl.ProposedAction{
						Invocation: hitl.ActionInvocation{Tool: "command", Args: map[string]any{"command": "example-operation"}},
						Scope:      hitl.ActionScope{SessionID: "chat", ProjectID: "project"},
						Execution:  hitl.ActionExecution{Contained: hitl.Contained{HostExecution: true, UnheldPathRules: unheld}},
					}
					first, err := approvals.Evaluate(t.Context(), action)
					testutil.FailErr(t, "evaluate before an approval", err)
					if want := !neverAsk || len(unheld) > 0; first.Required() != want {
						t.Fatalf("asks without an approval: %v, want %v", first.Required(), want)
					}
					if first.Required() {
						var cited []string
						for _, fact := range first.Decision.Cited {
							if fact.Key == gate.FactUnheldPathRule {
								cited = append(cited, fact.Value)
							}
						}
						if !slices.Equal(cited, unheld) {
							t.Errorf("the card names the rules %v, want %v", cited, unheld)
						}
					}

					earlier := action
					earlier.Execution.Contained.UnheldPathRules = named
					approvals.approveHostExecution(t, earlier)
					again, err := approvals.Evaluate(t.Context(), action)
					testutil.FailErr(t, "evaluate after the approval", err)
					added := slices.ContainsFunc(unheld, func(rule string) bool { return !slices.Contains(named, rule) })
					if again.Required() != added {
						t.Errorf("asks after the approval: %v, want %v", again.Required(), added)
					}
				})
			}
		}
	}
}

// approveHostExecution applies the approval for the rest of the chat.
func (g *RuleApprovalGate) approveHostExecution(t *testing.T, action hitl.ProposedAction) {
	t.Helper()
	decision := &gate.Decision{Posture: gate.PostureBalanced, Primary: api.GateUnobservedChannel, ReasonKey: "unobserved_channel:host_execution", Cited: []gate.Fact{{Gate: api.GateUnobservedChannel, Key: gate.FactBoundaryExecution, Value: "host_execution", Source: "host"}}}
	offers, err := g.GrantOffers(action, &hitl.ApprovalResult{Decision: decision})
	testutil.FailErr(t, "build approval offers", err)
	i := slices.IndexFunc(offers, func(offer hitl.ApprovalGrantOffer) bool {
		return offer.Rung == hitl.ApprovalRungChat && !offer.Disabled
	})
	if i < 0 {
		t.Fatalf("no approval for the chat in %+v", offers)
	}
	_, err = g.ApplyGrant(offers[i].Grant)
	testutil.FailErr(t, "apply the approval", err)
}
