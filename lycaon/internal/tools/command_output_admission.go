package tools

import (
	"context"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/secretcap"
)

// CommandOutputTarget identifies the resolved redirect destination.
type CommandOutputTarget struct {
	Path, DisplayPath, AttachedRootID string
}

// CommandOutputAdmission checks a destination and opens its receipt for staging.
type CommandOutputAdmission struct {
	Check func(context.Context, commandprogram.OutputDestination, CommandOutputTarget) error
	Begin func(context.Context, commandprogram.OutputDestination, CommandOutputTarget) (CommandOutputWrite, error)
}

type CommandOutputWrite struct {
	// PublishText publishes a text that names secrets. The references are
	// reviewed; write receives the text with the values in their places.
	PublishText func(ctx context.Context, staged CommandOutputText, write func(context.Context, ToolContext, string) (commandprogram.OutputPublished, error)) (commandprogram.OutputPublished, error)
	Publish     func(context.Context, func(context.Context, ToolContext) (commandprogram.OutputPublished, error)) (commandprogram.OutputPublished, error)
	Abandon     func(context.Context, error) error
}

// CommandOutputText is a staged text that names secrets.
type CommandOutputText struct {
	Text string
	// Place says where the text begins and ends in its file.
	Place secretcap.TextPlace
}
