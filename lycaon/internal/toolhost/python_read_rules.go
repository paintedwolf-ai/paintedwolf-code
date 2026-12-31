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
	tc tools.ToolContext
	// names and contents say what stays out of a listing and of a read.
	names, contents sandbox.LeftOutFiles
}

func newPythonReadRules(ctx context.Context, tc tools.ToolContext) *pythonReadRules {
	rules := &pythonReadRules{tc: tc}
	if files := sandbox.LeftOutFilesFrom(ctx); files != nil {
		rules.names, rules.contents = files.ForNames(), files
	}
	return rules
}

func (r *pythonReadRules) Hides(path string) bool {
	return r.names != nil && r.names.Key() != "" && r.names.Leave(path)
}

func (r *pythonReadRules) Holds(path string) bool {
	return r.contents != nil && r.contents.Key() != "" && r.contents.Holds(path)
}

func (r *pythonReadRules) ReviewRead(ctx context.Context, named, reached string) error {
	return projectpaths.ReviewRead(ctx, r.tc, named, reached)
}
