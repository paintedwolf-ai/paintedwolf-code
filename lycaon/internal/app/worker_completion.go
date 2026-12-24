package app

import (
	"context"

	"github.com/lycaon/lycaon/internal/tools"
	workertools "github.com/lycaon/lycaon/internal/tools/native/workercontrol"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func (b *serveBuilder) validateCoverage(ctx context.Context, task *wire.WorkerTask, review *wire.CoverageReview) error {
	return b.workflows.Manager.Assignments.ValidateCoverageCompletion(ctx, task, review)
}

// decodeCompleteLeg checks and records a report for the complete_leg tool.
func decodeCompleteLeg(b *serveBuilder) workertools.CompleteLegDecoder {
	return func(ctx context.Context, args map[string]any, tctx tools.ToolContext) (*wire.WorkerReportAcceptance, error) {
		return b.workerRuntime.DecodeCompleteLeg(ctx, args, tctx, b.validateCoverage)
	}
}

// checkCompleteLeg checks the arguments of a report that a row carries as the
// tool checks its call. The row records it when its command ends.
func checkCompleteLeg(b *serveBuilder) workertools.CompleteLegDecoder {
	return func(ctx context.Context, args map[string]any, tctx tools.ToolContext) (*wire.WorkerReportAcceptance, error) {
		if err := workertools.CheckLegSession(tctx); err != nil {
			return nil, err
		}
		if meta, ok := b.execution.Host.Registry.Meta(workertools.CompleteLegTool); ok {
			if reject := tools.ValidateCallArguments(workertools.CompleteLegTool, args, meta.ArgsSchema, tctx); reject != nil {
				return nil, reject
			}
		}
		return b.workerRuntime.CheckCompleteLeg(ctx, args, tctx, b.validateCoverage)
	}
}
