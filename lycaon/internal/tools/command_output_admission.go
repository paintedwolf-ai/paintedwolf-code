package tools

import (
	"context"
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
)

// CommandOutputTarget identifies the resolved redirect destination.
type CommandOutputTarget struct {
	Path, DisplayPath, AttachedRootID string
	// Approved is the file access the destination's review opened for this call,
	// and Approval what that review showed.
	Approved []pathgrant.Path
	Approval *OutputApproval
}

// OutputApproval is what an approval showed for the output of one execution.
type OutputApproval struct {
	ExecutionID string
	Shown       *hitl.ApprovalResult
}

// CommandOutputAdmission checks a destination and opens its receipt for staging.
type CommandOutputAdmission struct {
	Check func(context.Context, commandprogram.OutputDestination, CommandOutputTarget) error
	Begin func(context.Context, commandprogram.OutputDestination, CommandOutputTarget) (CommandOutputWrite, error)
}

type CommandOutputWrite struct {
	Publish func(context.Context, func(context.Context, ToolContext) (commandprogram.OutputPublished, error)) (commandprogram.OutputPublished, error)
	Abandon func(context.Context, error) error
}
