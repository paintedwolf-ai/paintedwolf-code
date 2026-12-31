package pythonruntime

import (
	"context"
	"github.com/lycaon/lycaon/internal/policycode"
	"testing"
	"testing/synctest"
	"time"
)

func TestWazeroGuestSleepSettlement(t *testing.T) {
	for _, tc := range []struct {
		name   string
		sleep  time.Duration
		first  policycode.Code
		expect policycode.Code
	}{
		{"ordinary wake", time.Millisecond, policycode.Code{}, policycode.Code{}},
		{"expired sleep", 30 * time.Second, policycode.Code{}, policycode.PythonCancelled},
		{"existing stop", 30 * time.Second, policycode.CommandEffectNotAllowed, policycode.CommandEffectNotAllowed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				ctx, cancel := context.WithTimeout(t.Context(), 400*time.Millisecond)
				defer cancel()
				latch := NewStopLatch(cancel)
				if !tc.first.IsZero() {
					latch.Trigger(TerminalStop{Code: tc.first, Reason: "first stop"})
				}
				returned := make(chan struct{})
				go func() {
					waitGuestSleep(ctx, latch, tc.sleep)
					close(returned)
				}()
				<-returned
				elapsed := time.Since(start)
				if tc.expect.IsZero() && elapsed < tc.sleep {
					t.Fatalf("ordinary sleep returned after %v, want >= %v", elapsed, tc.sleep)
				}
				if tc.expect == policycode.PythonCancelled && elapsed < 400*time.Millisecond {
					t.Fatalf("expired sleep returned after %v, want >= 400ms", elapsed)
				}
				var result ExecutionResult
				new(WazeroRuntime).classifyOutcome(ctx, latch, nil, &result)
				workspace := new(stubWorkspaceAdapter)
				settlePythonWorkspace(ctx, workspace, &result, latch)
				wantClean := tc.expect.IsZero()
				if !workspace.settled || workspace.settledClean != wantClean || result.CleanCompletion != wantClean {
					t.Fatalf("sleep settled=%t workspace_clean=%t clean_completion=%t", workspace.settled, workspace.settledClean, result.CleanCompletion)
				}
				if tc.expect.IsZero() {
					if result.Stop != nil {
						t.Fatal("ordinary sleep produced a terminal stop")
					}
				} else if result.Stop == nil || result.Stop.Code != tc.expect {
					t.Fatalf("expected terminal stop %s", tc.expect)
				}
			})
		})
	}
}
