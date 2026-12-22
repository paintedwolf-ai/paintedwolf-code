package workeradmission

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/toolrejection"
)

func TestCoordinationRecordsGateMatrix(t *testing.T) {
	for _, ruleDenied := range []bool{false, true} {
		for _, callerHasCoord := range []bool{false, true} {
			for _, workerHasCoord := range []bool{false, true} {
				var observed int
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
					CheckRuleDenial: func(context.Context, string, string, string, string) (*CoordinationRuleDenial, error) {
						if !ruleDenied {
							return nil, nil
						}
						return &CoordinationRuleDenial{
							Category: "records",
							Pattern:  "coordination",
							UnitID:   "approvals/rules/no-workers",
							Scope:    "project",
						}, nil
					},
					OnRuleDenied: func(string, CoordinationRuleDenial) {
						observed++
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
					if rej.Code != CodeCoordinationRecordsDenied || rej.Data["rule_id"] != "approvals/rules/no-workers" || observed != 1 {
						t.Fatalf("rule denial reject = %+v observed=%d, want %s with rule_id and observed=1", rej, observed, CodeCoordinationRecordsDenied)
					}
				} else if !callerHasCoord {
					if rej.Code != CodeCoordinationRecordsProfileRequired || rej.Data["records_profile"] != "caller" || rej.Data["rejection_reason"] != "coordinator_profile_missing_coordination" {
						t.Fatalf("caller profile reject = %+v", rej)
					}
				} else {
					if rej.Code != CodeCoordinationRecordsProfileRequired || rej.Data["records_profile"] != "worker" || rej.Data["rejection_reason"] != "worker_profile_missing_coordination" {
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
	noRule := func(context.Context, string, string, string, string) (*CoordinationRuleDenial, error) { return nil, nil }
	resolveOK := func(string) (string, bool) { return "worker", true }

	cases := []struct {
		name string
		gate *CoordinationRecordsGate
		in   CoordinationInstructInput
	}{
		{
			name: "missing_rule_checker",
			gate: &CoordinationRecordsGate{ProfileAllowsCoordination: allowAll, ResolveAgentProfile: resolveOK},
			in:   CoordinationInstructInput{SessionID: "s1", CallerProfile: "caller", AgentType: "implementer"},
		},
		{
			name: "missing_profile_checker",
			gate: &CoordinationRecordsGate{CheckRuleDenial: noRule, ResolveAgentProfile: resolveOK},
			in:   CoordinationInstructInput{SessionID: "s1", CallerProfile: "caller", AgentType: "implementer"},
		},
		{
			name: "empty_caller_profile",
			gate: &CoordinationRecordsGate{ProfileAllowsCoordination: allowAll, CheckRuleDenial: noRule, ResolveAgentProfile: resolveOK},
			in:   CoordinationInstructInput{SessionID: "s1", CallerProfile: "", AgentType: "implementer"},
		},
		{
			name: "unknown_profile_lookup",
			gate: &CoordinationRecordsGate{
				ProfileAllowsCoordination: func(context.Context, string, string) (bool, bool) { return false, false },
				CheckRuleDenial:           noRule,
				ResolveAgentProfile:       resolveOK,
			},
			in: CoordinationInstructInput{SessionID: "s1", CallerProfile: "caller", AgentType: "implementer"},
		},
		{
			name: "unresolved_worker_agent_profile",
			gate: &CoordinationRecordsGate{
				ProfileAllowsCoordination: allowAll,
				CheckRuleDenial:           noRule,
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

	// Rule evaluation error propagates unchanged.
	ruleErr := errors.New("approval store unreadable")
	gateErr := &CoordinationRecordsGate{
		ProfileAllowsCoordination: allowAll,
		ResolveAgentProfile:       resolveOK,
		CheckRuleDenial: func(context.Context, string, string, string, string) (*CoordinationRuleDenial, error) {
			return nil, ruleErr
		},
	}
	if err := gateErr.CheckInstruct(ctx, CoordinationInstructInput{SessionID: "s1", CallerProfile: "caller", AgentType: "implementer"}); !errors.Is(err, ruleErr) {
		t.Fatalf("rule eval error = %v, want %v", err, ruleErr)
	}
}
