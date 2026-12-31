package toolhost

import (
	"context"

	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

// pythonReadRules gives a program the answers about path rules that commands
// and file tools get.
type pythonReadRules struct {
	tc      tools.ToolContext
	leftOut sandbox.LeftOutFiles
}

func newPythonReadRules(ctx context.Context, tc tools.ToolContext) *pythonReadRules {
	rules := &pythonReadRules{tc: tc}
	if files := sandbox.LeftOutFilesFrom(ctx); files != nil {
		rules.leftOut = files.ForNames()
	}
	return rules
}

func (r *pythonReadRules) Hides(path string) bool {
	return r.leftOut != nil && r.leftOut.Key() != "" && r.leftOut.Leave(path)
}

func (r *pythonReadRules) ReviewRead(ctx context.Context, named, reached string) error {
	return projectpaths.ReviewRead(ctx, r.tc, named, reached)
}
