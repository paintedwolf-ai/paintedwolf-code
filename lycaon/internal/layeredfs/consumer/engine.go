// Package consumer answers what a worker view changed, from its journal or
// from a published checkpoint, in time that follows the number of changes.
package consumer

import (
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
)

// Engine reads the changes of one worker view.
type Engine struct {
	view        *adapter.PreparedView
	checkpoints *checkpoint.Store
}

// NewEngine returns the view's engine, registered for every path of the view.
func NewEngine(view *adapter.PreparedView, checkpoints *checkpoint.Store) *Engine {
	eng := &Engine{view: view, checkpoints: checkpoints}
	eng.registerViewPaths()
	return eng
}

func (e *Engine) registerViewPaths() {
	RegisterBranchEngine(e.view.PrimaryWorkPath, e)
	RegisterBranchEngine(e.view.RuntimeViewDir, e)
	for _, root := range e.view.Roots {
		RegisterBranchEngine(root.WorkspacePath, e)
	}
}

func hasPathPrefix(target, prefix string) bool {
	target, prefix = filepath.Clean(target), filepath.Clean(prefix)
	return target == prefix || strings.HasPrefix(target, prefix+string(filepath.Separator))
}
