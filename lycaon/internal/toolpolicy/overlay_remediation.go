package toolpolicy

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/rules"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
)

// isOverlayRemediationWrite admits a content-mutating call only when every
// actual write target resolves through the execution path authority
// (projectpaths.ResolveWrite) to a format-gated overlay file
// (settingsoverlay.ProjectOverlayPath) under a bound overlay root.
// Missing, ambiguous, external, or unresolvable authority always denies.
func isOverlayRemediationWrite(ctx context.Context, deps EngineDeps, sess *api.Session, eval rules.EvalContext, tool string, args map[string]any) bool {
	if !toolcontract.MutatesContent(tool) {
		return false
	}
	targets, ok := overlayRemediationTargets(tool, args)
	if !ok || len(targets) == 0 {
		return false
	}
	tctx, ok := overlayRemediationToolContext(ctx, deps, sess)
	if !ok {
		return false
	}
	allowed, ok := allowedOverlayRemediationPaths(eval)
	if !ok || len(allowed) == 0 {
		return false
	}
	for _, rawTarget := range targets {
		resolved, err := projectpaths.ResolveWrite(ctx, nil, tctx, rawTarget)
		if err != nil || resolved.External {
			return false
		}
		targetPath, ok := resolveStrictOverlayTarget(resolved.Abs)
		if !ok {
			return false
		}
		if _, permitted := allowed[targetPath]; !permitted {
			return false
		}
	}
	return true
}

// overlayRemediationTargets returns every actual write target for tool.
// Tools with unbounded walks or undeclared target shapes fail closed.
func overlayRemediationTargets(tool string, args map[string]any) ([]string, bool) {
	switch strings.TrimSpace(strings.ToLower(tool)) {
	case toolcontract.ToolWrite, toolcontract.ToolEdit, toolcontract.ToolReplaceLines:
		p, ok := requiredStringArg(args, "path")
		if !ok {
			return nil, false
		}
		return []string{p}, true
	case toolcontract.ToolJqEdit:
		if rawDest, exists := args["dest"]; exists {
			dest, ok := rawDest.(string)
			if !ok {
				return nil, false
			}
			if trimmed := strings.TrimSpace(dest); trimmed != "" {
				return []string{trimmed}, true
			}
		}
		p, ok := requiredStringArg(args, "path")
		if !ok {
			return nil, false
		}
		return []string{p}, true
	case toolcontract.ToolCodeRewrite:
		if rawRec, exists := args["recursive"]; exists {
			rec, ok := rawRec.(bool)
			if !ok || rec {
				return nil, false
			}
		}
		var out []string
		if rawPath, exists := args["path"]; exists {
			p, ok := rawPath.(string)
			if !ok || strings.TrimSpace(p) == "" {
				return nil, false
			}
			out = append(out, strings.TrimSpace(p))
		}
		if rawPaths, exists := args["paths"]; exists {
			paths, ok := stringSliceArg(rawPaths)
			if !ok || len(paths) == 0 {
				return nil, false
			}
			out = append(out, paths...)
		}
		if len(out) == 0 {
			return nil, false
		}
		return out, true
	default:
		return nil, false
	}
}

func requiredStringArg(args map[string]any, key string) (string, bool) {
	raw, ok := args[key].(string)
	if !ok {
		return "", false
	}
	trimmed := strings.TrimSpace(raw)
	return trimmed, trimmed != ""
}

func stringSliceArg(raw any) ([]string, bool) {
	switch v := raw.(type) {
	case []string:
		out := make([]string, 0, len(v))
		for _, item := range v {
			trimmed := strings.TrimSpace(item)
			if trimmed == "" {
				return nil, false
			}
			out = append(out, trimmed)
		}
		return out, true
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			s, ok := item.(string)
			if !ok || strings.TrimSpace(s) == "" {
				return nil, false
			}
			out = append(out, strings.TrimSpace(s))
		}
		return out, true
	default:
		return nil, false
	}
}

func overlayRemediationToolContext(ctx context.Context, deps EngineDeps, sess *api.Session) (tools.ToolContext, bool) {
	if sess == nil {
		return tools.ToolContext{}, false
	}
	var refs []projectroot.RootRef
	if deps.WorkspaceRoots != nil {
		resolved, err := deps.WorkspaceRoots(ctx, sess)
		if err != nil || len(resolved) == 0 {
			return tools.ToolContext{}, false
		}
		refs = resolved
	} else if workspace := strings.TrimSpace(sess.WorkspacePath); workspace != "" {
		rootID := strings.TrimSpace(sess.WorkspaceRootID)
		if rootID == "" {
			rootID = "primary"
		}
		refs = []projectroot.RootRef{{ID: rootID, Path: workspace, IsPrimary: true}}
	} else {
		return tools.ToolContext{}, false
	}

	activeRootID := strings.TrimSpace(sess.WorkspaceRootID)
	if activeRootID == "" {
		if primary, err := projectroot.PrimaryRoot(refs); err == nil {
			activeRootID = primary.ID
		}
	}
	return tools.ToolContext{
		Identity: tools.InvocationIdentity{
			SessionID:       sess.ID,
			ParentSessionID: sess.ParentSessionID,
			ProjectID:       sess.ProjectID,
		},
		Source: tools.InvocationSource{
			Roots:        refs,
			ActiveRootID: activeRootID,
		},
	}, true
}

func allowedOverlayRemediationPaths(eval rules.EvalContext) (map[string]struct{}, bool) {
	candidates := eval.OverlayRootPaths
	if len(candidates) == 0 && strings.TrimSpace(eval.ProjectDir) != "" {
		candidates = []string{eval.ProjectDir}
	}
	if len(candidates) == 0 {
		return nil, false
	}
	allowed := make(map[string]struct{})
	for _, root := range candidates {
		trimmed := strings.TrimSpace(root)
		if trimmed == "" {
			continue
		}
		resolvedRoot, ok := resolveExistingDir(trimmed)
		if !ok {
			return nil, false
		}
		for _, name := range settingsoverlay.FormatGatedFiles() {
			allowed[settingsoverlay.ProjectOverlayPath(resolvedRoot, name)] = struct{}{}
		}
	}
	return allowed, len(allowed) > 0
}

func resolveExistingDir(dir string) (string, bool) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", false
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", false
	}
	info, err := os.Stat(resolved)
	if err != nil || !info.IsDir() {
		return "", false
	}
	return resolved, true
}

// resolveStrictOverlayTarget resolves symlinks on target (or on its existing
// parent directory up to the overlay root when creating a not-yet-present
// overlay file). Unresolvable paths and dangling symlinks always fail closed.
func resolveStrictOverlayTarget(absPath string) (string, bool) {
	clean := filepath.Clean(absPath)
	if !filepath.IsAbs(clean) {
		return "", false
	}
	if _, err := os.Lstat(clean); err == nil {
		resolved, err := filepath.EvalSymlinks(clean)
		if err != nil {
			return "", false
		}
		return resolved, true
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", false
	}

	parent := filepath.Dir(clean)
	if _, err := os.Lstat(parent); err == nil {
		resolvedParent, err := filepath.EvalSymlinks(parent)
		if err != nil {
			return "", false
		}
		return filepath.Join(resolvedParent, filepath.Base(clean)), true
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", false
	}

	grandparent := filepath.Dir(parent)
	resolvedGrandparent, err := filepath.EvalSymlinks(grandparent)
	if err != nil {
		return "", false
	}
	return filepath.Join(resolvedGrandparent, filepath.Base(parent), filepath.Base(clean)), true
}
