package toolhost

import (
	"context"
	"io/fs"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/pythondocuments"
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
	protected       *pythonProtectedPaths
	roots           []pythondocuments.HostRootConfig
}

func newPythonReadRules(ctx context.Context, tc tools.ToolContext, protected *pythonProtectedPaths, roots []pythondocuments.HostRootConfig) *pythonReadRules {
	rules := &pythonReadRules{tc: tc, protected: protected, roots: roots}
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
	// A program can reach a protected file under a name it gave the file itself.
	canonical := fspath.CanonicalPath(reached)
	for _, root := range r.roots {
		if !r.protected.admits(fspath.CanonicalPath(root.Dir), "", canonical, pythondocuments.PathContent, false) {
			return fs.ErrPermission
		}
	}
	if err := projectpaths.ReviewRead(ctx, r.tc, named, reached); err != nil {
		return err
	}
	return projectpaths.AdmitAskedRead(r.tc, reached)
}
