package toolpolicy

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/rules"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/internal/toolschema"
	"github.com/lycaon/lycaon/pkg/api"
)

type pathArgumentsProvider interface {
	PathArguments(ctx context.Context, sessionID, tool string) []string
}

// isOverlayRemediationWrite admits a content-mutating call only when every
// collected path target resolves to a format-gated overlay file under a bound
// overlay root; missing or unresolvable targets deny.
func isOverlayRemediationWrite(ctx context.Context, deps EngineDeps, sess *api.Session, eval rules.EvalContext, tool string, args map[string]any) bool {
	if !toolcontract.MutatesContent(tool) {
		return false
	}
	targets := declaredPathTargets(ctx, deps, sess, tool, args)
	return len(targets) > 0 && overlayRemediationTargets(ctx, deps, sess, eval, targets)
}

// isOverlayRemediationOperation admits an operation of a program that touches
// no file but the format-gated overlay files under a bound overlay root. An
// operation whose files are unknown, that starts a program or that reaches the
// network is not admitted.
func isOverlayRemediationOperation(ctx context.Context, deps EngineDeps, sess *api.Session, eval rules.EvalContext, bound toolcontract.BoundOperation, args map[string]any) bool {
	if bound.Pure() {
		return true
	}
	classes := bound.Effects().Classes()
	reads := slices.Equal(classes, []toolcontract.CommandEffectClass{toolcontract.CommandReadOnly})
	if !reads && !slices.Equal(classes, []toolcontract.CommandEffectClass{toolcontract.CommandMutation}) {
		return false
	}
	paths, known := toolcontract.CommandPathsFrom(args)
	targets := append(append(paths.Reads, paths.Writes...), declaredPathTargets(ctx, deps, sess, eval.ToolName, args)...)
	if len(targets) == 0 {
		return known && reads
	}
	return overlayRemediationTargets(ctx, deps, sess, eval, targets)
}

func overlayRemediationTargets(ctx context.Context, deps EngineDeps, sess *api.Session, eval rules.EvalContext, targets []string) bool {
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

func declaredPathTargets(ctx context.Context, deps EngineDeps, sess *api.Session, tool string, args map[string]any) []string {
	if sess == nil || args == nil || deps.ToolLister == nil {
		return nil
	}
	provider, ok := deps.ToolLister.(pathArgumentsProvider)
	if !ok {
		return nil
	}
	declared := provider.PathArguments(ctx, sess.ID, tool)
	if len(declared) == 0 {
		return nil
	}
	return toolschema.PathArgumentValues(declared, args)
}

func overlayRemediationToolContext(ctx context.Context, deps EngineDeps, sess *api.Session) (tools.ToolContext, bool) {
	if sess == nil || deps.WorkspaceRoots == nil {
		return tools.ToolContext{}, false
	}
	refs, err := deps.WorkspaceRoots(ctx, sess)
	if err != nil || len(refs) == 0 {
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
			RootSessionID:   sess.RootSessionID,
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
	info, err := os.Stat(abs)
	if err != nil || !info.IsDir() {
		return "", false
	}
	resolved := fspath.CanonicalPath(abs)
	if resolved == "" {
		return "", false
	}
	return resolved, true
}

// resolveStrictOverlayTarget resolves target through the shared canonical path
// authority, refusing relative paths, dangling symlinks, and unresolvable tails.
func resolveStrictOverlayTarget(absPath string) (string, bool) {
	clean := filepath.Clean(absPath)
	if !filepath.IsAbs(clean) {
		return "", false
	}
	if info, err := os.Lstat(clean); err == nil && info.Mode()&os.ModeSymlink != 0 {
		if _, statErr := os.Stat(clean); statErr != nil {
			return "", false
		}
	}
	return fspath.CanonicalPathOrMissing(clean)
}
