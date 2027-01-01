package tools

import (
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/projectroot"
)

// PathDisplay renders a path as results spell it: worker-branch copies stay
// relative, session areas use $scratch/$output variables, attached-root paths
// qualify by @label off the session folder, and a path no folder answers for
// stays as spelled. A display that is already relative passes through unchanged.
func (c ToolContext) PathDisplay(path string) string {
	if path == "" || !filepath.IsAbs(path) {
		return path
	}
	if rel := enginepaths.RewriteWorkerBranchPaths(path); rel != "" && !filepath.IsAbs(rel) {
		return rel
	}
	if canonical := fspath.CanonicalPath(path); canonical != "" {
		if display, ok := c.SessionAreas().DisplayAbs(canonical, "$"); ok {
			return display
		}
	}
	if root, _, ok := projectroot.MatchRoot(c.Source.Roots, path); ok {
		return projectroot.Qualify(c.Source.Roots, c.Source.ActiveRootID, root, path)
	}
	return path
}

// SessionAreas are the session's scratch and output folders in canonical form.
func (c ToolContext) SessionAreas() projectroot.SessionAreas {
	return projectroot.SessionAreas{
		Scratch: canonicalSessionDir(c.Host.SessionScratchDir),
		Output:  canonicalSessionDir(c.Host.SessionOutputDir),
	}
}

func canonicalSessionDir(dir string) string {
	trimmed := strings.TrimSpace(dir)
	if trimmed == "" {
		return ""
	}
	return fspath.CanonicalPath(trimmed)
}

// ChangedNames names what the call changed: its files and databases, how many
// it does not name, and the relations it wrote records in.
func (c ToolContext) ChangedNames() (names []string, more int, records []string) {
	out := c.Effects.Out
	if out == nil {
		return nil, 0, nil
	}
	var paths []string
	out.WithLock(func(o *ToolInvocationOut) {
		paths, more = append(paths, o.ChangedFiles.Paths...), o.ChangedFiles.Omitted
		names = append(names, o.changedDatabases...)
		records = append(records, o.recordsWritten...)
	})
	for i, path := range paths {
		paths[i] = c.PathDisplay(path)
	}
	return append(paths, names...), more, records
}
