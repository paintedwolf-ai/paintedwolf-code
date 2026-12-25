package workeradmission

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

func TestCoordinationRecordsGateMatrix(t *testing.T) {
	for _, ruleDenied := range []bool{false, true} {
		for _, callerHasCoord := range []bool{false, true} {
			for _, workerHasCoord := range []bool{false, true} {
				gate := &CoordinationRecordsGate{
					ProfileAllowsCoordination: func(_ context.Context, _, profileID string) (bool, bool) {
						switch profileID {
						case "caller":
							return callerHasCoord, true
						case "worker":
							return workerHasCoord, true
						default:
							return false, false
						}
					},
					ResolveAgentProfile: func(agentType string) (string, bool) {
						if agentType == "implementer" {
							return "worker", true
						}
						return "", false
					},
					CheckRule: func(context.Context, string, string, string) (*CoordinationRule, error) {
						if !ruleDenied {
							return nil, nil
						}
						return &CoordinationRule{
							Pattern: "coordination",
							UnitID:  "approvals/rules/no-workers",
							Scope:   "project",
						}, nil
					},
				}

				err := gate.CheckStart(context.Background(), CoordinationStartInput{
					Tool:          "task",
					ProjectID:     "p1",
					SessionID:     "s1",
					RootSessionID: "s1",
					CallerProfile: "caller",
					WorkerProfile: "worker",
					AgentType:     "implementer",
				})
				wantAllowed := !ruleDenied && callerHasCoord && workerHasCoord
				if wantAllowed {
					if err != nil {
						t.Fatalf("CheckStart(denied=%t caller=%t worker=%t) = %v, want nil", ruleDenied, callerHasCoord, workerHasCoord, err)
					}
					continue
				}
				var rej *toolrejection.ToolReject
				if !errors.As(err, &rej) {
					t.Fatalf("CheckStart(denied=%t caller=%t worker=%t) = %v, want ToolReject", ruleDenied, callerHasCoord, workerHasCoord, err)
				}
				if ruleDenied {
					if rej.Code != policycode.CoordinationRecordsDenied || rej.Data["rule_id"] != "approvals/rules/no-workers" {
						t.Fatalf("rule denial reject = %+v, want %s with rule_id", rej, policycode.CoordinationRecordsDenied)
					}
				} else if !callerHasCoord {
					if rej.Code != policycode.CoordinationRecordsProfileRequired || rej.Data["records_profile"] != "caller" || rej.Data["agent_type"] != nil {
						t.Fatalf("caller profile reject = %+v", rej)
					}
				} else {
					if rej.Code != policycode.CoordinationRecordsProfileRequired || rej.Data["records_profile"] != "worker" || rej.Data["agent_type"] != "implementer" {
						t.Fatalf("worker profile reject = %+v", rej)
					}
				}
			}
		}
	}
}

func TestCoordinationRecordsGateFailsClosedOnUnavailableAuthority(t *testing.T) {
	ctx := context.Background()
	allowAll := func(context.Context, string, string) (bool, bool) { return true, true }
	noRule := func(context.Context, string, string, string) (*CoordinationRule, error) {
		return nil, nil
	}
	resolveOK := func(string) (string, bool) { return "worker", true }

	cases := []struct {
		name string
		gate *CoordinationRecordsGate
		in   CoordinationInstructInput
	}{
		{
			name: "nil_gate_receiver",
			gate: nil,
			in:   CoordinationInstructInput{SessionID: "s1", CallerProfile: "caller", AgentType: "implementer"},
		},
		{
			name: "missing_rule_checker",
			gate: &CoordinationRecordsGate{ProfileAllowsCoordination: allowAll, ResolveAgentProfile: resolveOK},
			in:   CoordinationInstructInput{SessionID: "s1", CallerProfile: "caller", AgentType: "implementer"},
		},
		{
			name: "missing_profile_checker",
			gate: &CoordinationRecordsGate{CheckRule: noRule, ResolveAgentProfile: resolveOK},
			in:   CoordinationInstructInput{SessionID: "s1", CallerProfile: "caller", AgentType: "implementer"},
		},
		{
			name: "empty_caller_profile",
			gate: &CoordinationRecordsGate{ProfileAllowsCoordination: allowAll, CheckRule: noRule, ResolveAgentProfile: resolveOK},
			in:   CoordinationInstructInput{SessionID: "s1", CallerProfile: "", AgentType: "implementer"},
		},
		{
			name: "unknown_profile_lookup",
			gate: &CoordinationRecordsGate{
				ProfileAllowsCoordination: func(context.Context, string, string) (bool, bool) { return false, false },
				CheckRule:                 noRule,
				ResolveAgentProfile:       resolveOK,
			},
			in: CoordinationInstructInput{SessionID: "s1", CallerProfile: "caller", AgentType: "implementer"},
		},
		{
			name: "unresolved_worker_agent_profile",
			gate: &CoordinationRecordsGate{
				ProfileAllowsCoordination: allowAll,
				CheckRule:                 noRule,
				ResolveAgentProfile:       func(string) (string, bool) { return "", false },
			},
			in: CoordinationInstructInput{SessionID: "s1", CallerProfile: "caller", AgentType: "unknown-agent"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.gate.CheckInstruct(ctx, tc.in)
			if !errors.Is(err, ErrCoordinationAuthorityUnavailable) {
				t.Fatalf("CheckInstruct(%s) = %v, want ErrCoordinationAuthorityUnavailable", tc.name, err)
			}
			var rej *toolrejection.ToolReject
			if errors.As(err, &rej) {
				t.Fatalf("CheckInstruct(%s) returned ToolReject %+v; unavailability must remain distinct from profile omission or deny", tc.name, rej)
			}
		})
	}

	var nilGate *CoordinationRecordsGate
	if err := nilGate.CheckStart(ctx, CoordinationStartInput{SessionID: "s1", CallerProfile: "caller", AgentType: "implementer"}); !errors.Is(err, ErrCoordinationAuthorityUnavailable) {
		t.Fatalf("nil CheckStart = %v, want ErrCoordinationAuthorityUnavailable", err)
	}

	// Rule evaluation backend error is classified as ErrCoordinationAuthorityUnavailable
	// (distinct from explicit COORDINATION_RECORDS_DENIED) and preserves cause.
	ruleErr := errors.New("approval store unreadable")
	gateErr := &CoordinationRecordsGate{
		ProfileAllowsCoordination: allowAll,
		ResolveAgentProfile:       resolveOK,
		CheckRule: func(context.Context, string, string, string) (*CoordinationRule, error) {
			return nil, ruleErr
		},
	}
	err := gateErr.CheckInstruct(ctx, CoordinationInstructInput{SessionID: "s1", CallerProfile: "caller", AgentType: "implementer"})
	if !errors.Is(err, ErrCoordinationAuthorityUnavailable) || !errors.Is(err, ruleErr) {
		t.Fatalf("rule eval error = %v, want ErrCoordinationAuthorityUnavailable wrapping %v", err, ruleErr)
	}
	var rej *toolrejection.ToolReject
	if errors.As(err, &rej) {
		t.Fatalf("rule eval error returned ToolReject %+v; backend failure must remain distinct from denial", rej)
	}
}

func TestCoordinationRuleFromDistinguishesToolDenial(t *testing.T) {
	// A plain tool:task deny rule must NOT be classified as a coordination records denial.
	if got := CoordinationRuleFrom(true, []CoordinationRuleMatch{
		{Category: "tool", Pattern: "task", Effect: "deny", UnitID: "approvals/rules/deny-task", Scope: "project"},
	}); got != nil {
		t.Fatalf("tool deny rule misclassified as coordination denial: %+v", got)
	}
	// A records:coordination deny rule IS extracted, even alongside a tool rule.
	got := CoordinationRuleFrom(true, []CoordinationRuleMatch{
		{Category: "tool", Pattern: "task", Effect: "deny", UnitID: "approvals/rules/deny-task", Scope: "project"},
		{Category: "records", Pattern: "coordination", Effect: "deny", UnitID: "approvals/rules/deny-coord", Scope: "project"},
	})
	if got == nil || got.RuleName() != "approvals/rules/deny-coord" || got.Pattern != "coordination" || got.Asks {
		t.Fatalf("records deny extraction = %+v, want approvals/rules/deny-coord", got)
	}
	if got := CoordinationRuleFrom(false, []CoordinationRuleMatch{
		{Category: "records", Pattern: "coordination", Effect: "deny"},
	}); got != nil {
		t.Fatalf("non-denied result returned denial: %+v", got)
	}
	// An ask counts only from a records rule, and only while nothing denies.
	asking := []CoordinationRuleMatch{
		{Category: "tool", Pattern: "task", Effect: "ask", UnitID: "approvals/rules/ask-task"},
		{Category: "records", Pattern: "coordination", Effect: "ask", UnitID: "approvals/rules/ask-coord"},
	}
	if got := CoordinationRuleFrom(false, asking); got == nil || !got.Asks || got.RuleName() != "approvals/rules/ask-coord" {
		t.Fatalf("records ask extraction = %+v, want approvals/rules/ask-coord asking", got)
	}
	if got := CoordinationRuleFrom(false, asking[:1]); got != nil {
		t.Fatalf("a tool's ask rule was taken for one on coordination: %+v", got)
	}
}
