package portablepython

import (
	"context"
	"errors"
	"io/fs"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

type declinedReads struct{ asked int }

func (r *declinedReads) Hides(string) bool { return false }

func (r *declinedReads) Holds(path string) bool { return path == "/held" }

func (r *declinedReads) ReviewRead(context.Context, string, string) error {
	r.asked++
	return &toolrejection.ToolReject{Code: policycode.ApprovalDenied}
}

func TestReadGuardEndsTheProgramAtADeclinedFile(t *testing.T) {
	ended := false
	rules := &declinedReads{}
	guard := &readGuard{rules: rules, latch: pythonruntime.NewStopLatch(func() { ended = true })}
	err := guard.ReviewRead(pythonruntime.WithParentOperationID(t.Context(), "op-1"), "/held", "/held")
	stop := guard.latch.Stop()
	if !errors.Is(err, fs.ErrPermission) || !ended || stop == nil || stop.Code != policycode.ApprovalDenied || stop.OperationID != "op-1" {
		t.Fatalf("err = %v, ended = %v, stop = %+v", err, ended, stop)
	}
	if guard.refused == nil || guard.refused.Code != policycode.ApprovalDenied {
		t.Fatalf("refused = %+v", guard.refused)
	}
}

// Visitors of a preview come after the call has ended, when nobody can be asked.
func TestReadGuardOfAPreviewAsksNobody(t *testing.T) {
	rules := &declinedReads{}
	guard := &readGuard{rules: rules, latch: pythonruntime.NewStopLatch(func() {}), serving: true}
	for _, tc := range []struct {
		named, reached string
		held           bool
	}{{"/held", "/held", true}, {"/link", "/held", true}, {"/held", "/free", true}, {"/free", "/free", false}} {
		if err := guard.ReviewRead(t.Context(), tc.named, tc.reached); errors.Is(err, fs.ErrPermission) != tc.held {
			t.Errorf("%s at %s: %v", tc.named, tc.reached, err)
		}
	}
	if rules.asked != 0 || guard.latch.Stopped() {
		t.Fatalf("asked %d times, stopped = %v", rules.asked, guard.latch.Stopped())
	}
}
