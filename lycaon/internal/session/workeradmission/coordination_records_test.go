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
				gate := &CoordinationRecordsGate{
					ProfileAllowsCoordination: func(_ context.Context, _, profileID string) (bool, bool) {
						switch profileID {
						case "caller":
							return callerHasCoord, true
						case "worker":
							return workerHasCoord, true
						default:
							return true, false
						}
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
					if rej.Code != CodeCoordinationRecordsDenied || rej.Data["rule_id"] != "approvals/rules/no-workers" {
						t.Fatalf("rule denial reject = %+v, want %s with rule_id", rej, CodeCoordinationRecordsDenied)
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
