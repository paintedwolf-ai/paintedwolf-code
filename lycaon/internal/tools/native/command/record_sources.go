package command

import (
	"context"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

// RecordSources finds the source locations that the shown record rows were
// observed at.
type RecordSources func(context.Context, tools.ToolContext, []evidence.ShownRecord) (*api.SourceContext, error)
