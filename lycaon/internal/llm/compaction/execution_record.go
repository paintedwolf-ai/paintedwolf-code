package compaction

import (
	"context"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/pkg/api"
)

func continuationExecution(result *api.ToolResult) *messageview.ContinuationExecution {
	if result == nil || result.ToolCallID == "" {
		return nil
	}
	out := &messageview.ContinuationExecution{CallID: result.ToolCallID, Outcome: string(result.Outcome)}
	if receipt := result.Invocation; receipt != nil && receipt.ToolCallID == result.ToolCallID {
		out.ReceiptID, out.Status, out.Invoked = receipt.ID, string(receipt.Status), receipt.Invoked
		out.SourceRevision = receipt.SourceRevision
		// The host judges every program it runs; only a stated check is a verification.
		if _, check := commandprogram.RecordedCheck(context.Background(), result.Tool, result.ToolArgs, ""); check {
			out.SourceVerdict = receipt.SourceVerdict
		}
		if receipt.Failure != nil {
			out.StopCode = receipt.Failure.Code
		}
	}
	if process := result.Process; process != nil {
		out.ProcessHandle = process.Handle
	}
	if program := result.CommandProgram; program != nil && out.ReceiptID != "" && program.ParentReceiptID == out.ReceiptID {
		out.ProgramID, out.ProgramState, out.ProgramSource = program.ID, string(program.State), program.SourceRef
		if len(program.Activities) > 0 {
			out.Effects = &messageview.ContinuationEffects{}
		}
		for _, activity := range program.Activities {
			out.Effects.Completed += activity.CompletedEffects
			out.Effects.Uncertain += activity.UncertainEffects
			if activity.JobHandle != "" {
				out.BackgroundHandles = append(out.BackgroundHandles, activity.JobHandle)
			}
		}
		if program.StatusCode != nil {
			code := *program.StatusCode
			out.ExitCode = &code
		}
		if program.StopCode != "" {
			out.StopCode = program.StopCode
		}
	}
	return out
}
