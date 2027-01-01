package toolrejection

import (
	"context"
	"errors"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/policycode"
)

// CallInterrupted reports whether a call that returned err was cut off, by a
// stop or by the end of the turn around it. A refusal is the call's answer, and
// so is a timeout of its own.
func CallInterrupted(ctx context.Context, err error) bool {
	if err == nil {
		return false
	}
	if refusal, ok := guidance.RefusalFromError(err); ok {
		return refusal.Code() == policycode.ToolOwnerInterrupted
	}
	if reject := AsToolReject(err); reject != nil {
		return reject.Code == policycode.ToolOwnerInterrupted
	}
	return errors.Is(err, context.Canceled) || ctx.Err() != nil
}
