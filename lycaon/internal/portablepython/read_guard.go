package portablepython

import (
	"context"
	"io/fs"

	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

// readGuard ends a program at a file that a person's rules or answer keep from
// it, as a refused request does.
type readGuard struct {
	rules pythondocuments.ReadRules
	latch *pythonruntime.StopLatch
	// serving is set for a preview: its visitors read after the call has ended,
	// so nobody is asked and a held file stays out.
	serving bool
	refused *toolrejection.ToolReject
}

func (g *readGuard) Hides(path string) bool {
	return g.rules != nil && g.rules.Hides(path)
}

func (g *readGuard) Holds(path string) bool {
	return g.rules != nil && g.rules.Holds(path)
}

func (g *readGuard) ReviewRead(ctx context.Context, named, reached string) error {
	switch {
	case g.rules == nil:
		return nil
	case g.serving:
		if g.rules.Holds(reached) || g.rules.Holds(named) {
			return fs.ErrPermission
		}
		return nil
	}
	err := g.rules.ReviewRead(ctx, named, reached)
	reject := toolrejection.AsToolReject(err)
	if reject == nil {
		return err
	}
	if g.latch.Trigger(pythonruntime.TerminalStop{
		OperationID: pythonruntime.ParentOperationID(ctx), Code: reject.Code, Reason: reject.Code.String(),
	}) {
		g.refused = reject
	}
	return fs.ErrPermission
}
