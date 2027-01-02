package toolrejection

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
)

func TestCallInterruptedSeparatesAStopFromAnAnswer(t *testing.T) {
	live := t.Context()
	ended, end := context.WithCancel(t.Context())
	end()
	refused := &ToolReject{Code: policycode.ToolArgsInvalid}
	for name, tc := range map[string]struct {
		ctx  context.Context
		err  error
		want bool
	}{
		"no error":                        {ctx: ended, err: nil},
		"own timeout":                     {ctx: live, err: fmt.Errorf("request: %w", context.DeadlineExceeded)},
		"failure":                         {ctx: live, err: errors.New("failed")},
		"stopped":                         {ctx: live, err: fmt.Errorf("wait: %w", context.Canceled), want: true},
		"failure after the turn ended":    {ctx: ended, err: errors.New("signal: killed"), want: true},
		"refusal after the turn ended":    {ctx: ended, err: errors.Join(refused, context.Canceled)},
		"interruption stated as a reject": {ctx: live, err: &ToolReject{Code: policycode.ToolOwnerInterrupted}, want: true},
	} {
		if got := CallInterrupted(tc.ctx, tc.err); got != tc.want {
			t.Errorf("%s: interrupted = %v, want %v", name, got, tc.want)
		}
	}
}
