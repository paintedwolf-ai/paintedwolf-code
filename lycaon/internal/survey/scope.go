package survey

import (
	"context"

	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/tools"
)

type layoutCatalogObserver interface {
	Observe(context.Context, string, []sourcecatalog.Root) (sourcecatalog.Snapshot, error)
}

// Scope is the workspace context for survey probe execution.
type Scope struct {
	Boundary       *sandbox.Boundary
	ToolCtx        tools.ToolContext
	SourceCatalog  *sourcecatalog.Catalog
	ReadFilter     sandbox.ReadFilter
	LayoutDepth    *int64
	layoutObserver layoutCatalogObserver
}
