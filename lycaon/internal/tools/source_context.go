package tools

import (
	"context"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sourceref"
	"github.com/lycaon/lycaon/pkg/api"
)

// RecordSourceLocation records a location explicitly represented by a tool result.
func (c ToolContext) RecordSourceLocation(target api.NavigationTarget) {
	if c.Effects.Out == nil || target.ProjectID != c.Identity.ProjectID || !sourceref.Valid(target) {
		return
	}
	c.Effects.Out.recordSourceLocation(target)
}

func (c ToolContext) enrichCheckoutTarget(target *api.NavigationTarget, absPath string) {
	if c.Source.CheckoutUsage == nil || c.Source.WorkerBranchRoot != "" || absPath == "" {
		return
	}
	resolved, ok := c.Source.CheckoutUsage.ResolvePathCheckout(c.Identity.ProjectID, absPath)
	if !ok {
		return
	}
	target.RepoID = resolved.RepoID
	target.WorktreeID = resolved.WorktreeID
	if resolved.RootID != "" && resolved.RootRel != "" && resolved.RootRel != "." {
		target.RootID = resolved.RootID
		target.Path = resolved.RootRel
		target.FileID = ""
	}
}

// CheckoutFileLocation names the registered checkout holding absPath, with the
// attached root that checkout mirrors and the path within that root.
func (c ToolContext) CheckoutFileLocation(absPath string) (api.FileEditCheckout, bool) {
	if c.Source.CheckoutUsage == nil || c.Source.WorkerBranchRoot != "" || absPath == "" {
		return api.FileEditCheckout{}, false
	}
	resolved, ok := c.Source.CheckoutUsage.ResolvePathCheckout(c.Identity.ProjectID, absPath)
	if !ok || resolved.WorktreeID == "" || resolved.RootID == "" || resolved.RootRel == "" || resolved.RootRel == "." {
		return api.FileEditCheckout{}, false
	}
	return api.FileEditCheckout{WorktreeID: resolved.WorktreeID, RootID: resolved.RootID, Path: resolved.RootRel}, true
}

// RecordSourceIdentity records a location the tool already resolved, so the
// result carries {RootID, ScopeRel} instead of re-resolving a display string.
func (c ToolContext) RecordSourceIdentity(rootID, scopeRel string, kind api.NavigationEntryKind) {
	if c.Effects.Out == nil || c.Identity.ProjectID == "" {
		return
	}
	if rootID == "" || scopeRel == "" || scopeRel == "." {
		return
	}
	target := api.NavigationTarget{ProjectID: c.Identity.ProjectID, RootID: rootID, Path: scopeRel, EntryKind: kind}
	if c.Source.WorkerBranchRoot != "" {
		target.WorkerID = c.Identity.WorkerJobID
	} else {
		for _, r := range c.Source.Roots {
			if r.ID == rootID && r.Path != "" {
				c.enrichCheckoutTarget(&target, filepath.Join(r.Path, filepath.FromSlash(scopeRel)))
				break
			}
		}
	}
	c.RecordSourceLocation(target)
}

// RecordSourcePath resolves a structured producer path in its workspace.
func (c ToolContext) RecordSourcePath(value string, kind api.NavigationEntryKind) {
	c.recordSourcePathWith(value, kind, c.RecordedLocation)
}

// RecordWriteSourcePath resolves an authorized write destination in its
// workspace, including outside paths permitted by sourcescope.OutsideRecordingPolicy.
func (c ToolContext) RecordWriteSourcePath(value string, kind api.NavigationEntryKind) {
	c.recordSourcePathWith(value, kind, c.RecordedWriteLocation)
}

func (c ToolContext) recordSourcePathWith(value string, kind api.NavigationEntryKind, locate func(string) (projectroot.RootRef, string, bool)) {
	if c.Effects.Out == nil || c.Identity.ProjectID == "" {
		return
	}
	if c.Effects.Out.SourceContext != nil && c.Effects.Out.SourceContext.Truncated {
		return
	}
	if c.Source.WorkerBranchRoot == "" && c.Source.CheckoutUsage != nil && filepath.IsAbs(value) {
		if resolved, ok := c.Source.CheckoutUsage.ResolvePathCheckout(c.Identity.ProjectID, value); ok && resolved.RootID != "" && resolved.RootRel != "" && resolved.RootRel != "." {
			c.RecordSourceLocation(api.NavigationTarget{
				ProjectID:  c.Identity.ProjectID,
				RepoID:     resolved.RepoID,
				WorktreeID: resolved.WorktreeID,
				RootID:     resolved.RootID,
				Path:       resolved.RootRel,
				EntryKind:  kind,
			})
			return
		}
	}
	root, path, ok := locate(value)
	if !ok {
		return
	}
	target := api.NavigationTarget{ProjectID: c.Identity.ProjectID, RootID: root.ID, Path: path, EntryKind: kind}
	if c.Source.WorkerBranchRoot != "" {
		target.WorkerID = c.Identity.WorkerJobID
	} else if root.Path != "" {
		c.enrichCheckoutTarget(&target, filepath.Join(root.Path, filepath.FromSlash(path)))
	}
	c.RecordSourceLocation(target)
}

// RecordChangedFile records an observed completed file effect path on the invocation.
func (c ToolContext) RecordChangedFile(ctx context.Context, absPath string) {
	if c.Effects.Out == nil || absPath == "" {
		return
	}
	c.Effects.Out.RecordChangedFile(ctx, absPath)
	c.NoteFileChange(absPath)
}

// NoteFileChange states on the call that it changed the file at absPath. The
// chat's scratch folder holds none of the person's work, so it does not count.
func (c ToolContext) NoteFileChange(absPath string) {
	if _, _, attached := c.SourceLocation(absPath); attached || !c.InSessionScratch(absPath) {
		c.Effects.Out.NoteFilesChanged()
	}
}

// RecordSourceContext adds the locations that recalled records come from.
func (c ToolContext) RecordSourceContext(context *api.SourceContext) {
	if context == nil || c.Effects.Out == nil {
		return
	}
	for _, target := range context.Locations {
		c.RecordSourceLocation(target)
	}
	if context.Truncated {
		c.Effects.Out.WithLock(func(o *ToolInvocationOut) { o.truncateSourceContext() })
	}
}
