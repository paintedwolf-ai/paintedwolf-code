package projectpaths

import (
	"path/filepath"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/tools"
)

// RecordedLocation maps a path as a call named it to where source history
// records a write there. It opens and admits nothing.
func RecordedLocation(tctx tools.ToolContext, modelPath string) (projectroot.RootRef, string, bool) {
	if _, rel, dir, addressed := sessionRel(tctx, modelPath); addressed {
		abs, err := projectroot.SessionPath(dir, rel)
		if dir == "" || err != nil {
			return projectroot.RootRef{}, "", false
		}
		return tctx.RecordedWriteLocation(abs)
	}
	if abs, root, err := projectroot.ResolveAbs(tctx.Source.Roots, tctx.Source.ActiveRootID, modelPath); err == nil {
		return root, projectroot.ScopeRel(root, abs), true
	}
	if !filepath.IsAbs(modelPath) {
		return projectroot.RootRef{}, "", false
	}
	return tctx.RecordedWriteLocation(modelPath)
}
