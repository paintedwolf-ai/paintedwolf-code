package toolhost

import (
	"context"
	"io/fs"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

// buildPythonRoots preserves logical root IDs and labels while addressing the
// same physical view as command. Worker writes go to the worker branch.
func buildPythonRoots(ctx context.Context, boundary *sandbox.Boundary, tc tools.ToolContext, toolName string, readOnly bool) ([]pythondocuments.HostRootConfig, []pythondocuments.RootSpec) {
	roots := make([]pythondocuments.HostRootConfig, 0, len(tc.Source.Roots))
	specs := make([]pythondocuments.RootSpec, 0, len(tc.Source.Roots))
	active, _ := projectroot.ActiveRoot(tc.Source.Roots, tc.Source.ActiveRootID)
	for _, root := range tc.Source.Roots {
		if root.Outside || root.Path == "" || root.ID == "" {
			continue
		}
		dir, err := tools.CallerRootDir(tc, root)
		if err != nil {
			continue
		}
		branch, err := tc.SourceBranch(root.ID)
		if err != nil {
			continue
		}
		label := root.Label
		if label == "" {
			label = root.ID
		}
		roots = append(roots, bindPythonRootPolicy(ctx, boundary, tc, toolName, pythondocuments.HostRootConfig{
			ID: root.ID, Branch: branch.String(), Dir: dir, ReadOnly: readOnly,
		}))
		specs = append(specs, pythondocuments.RootSpec{
			ID: root.ID, Label: label, Branch: branch.String(), Default: root.ID == active.ID, ReadOnly: readOnly,
		})
	}
	if scratchDir := strings.TrimSpace(tc.Host.SessionScratchDir); scratchDir != "" {
		roots = append(roots, pythondocuments.HostRootConfig{
			ID: projectroot.VirtualScratchLabel, Dir: filepath.Clean(scratchDir), ReadOnly: readOnly,
		})
		specs = append(specs, pythondocuments.RootSpec{
			ID: projectroot.VirtualScratchLabel, Label: projectroot.VirtualScratchLabel, ReadOnly: readOnly,
		})
	}
	if outputDir := strings.TrimSpace(tc.Host.SessionOutputDir); outputDir != "" {
		roots = append(roots, pythondocuments.HostRootConfig{
			ID: projectroot.VirtualOutputLabel, Dir: filepath.Clean(outputDir), ReadOnly: true,
		})
		specs = append(specs, pythondocuments.RootSpec{
			ID: projectroot.VirtualOutputLabel, Label: projectroot.VirtualOutputLabel, ReadOnly: true,
		})
	}
	return roots, specs
}

// resolvePythonScript maps a command operand to its mounted guest path.
func resolvePythonScript(tc tools.ToolContext, raw string) (string, error) {
	operand := raw
	if expanded, matched, err := projectroot.ExpandVariableAddress(tc.Source.Roots, operand); matched {
		if err != nil {
			return "", toolrejection.RejectInvalidArguments("TOOL_ARGS_INVALID", map[string]any{"reason": err.Error(), "tool": "command"})
		}
		operand = expanded
	}
	if rest, ok := strings.CutPrefix(operand, "@"); ok {
		label, sub, _ := strings.Cut(rest, "/")
		if label == projectroot.VirtualScratchLabel || label == projectroot.VirtualOutputLabel {
			return formatGuestRootPath(label, sub), nil
		}
		for _, root := range tc.Source.Roots {
			if !root.Outside && root.Path != "" && root.Label != "" && strings.EqualFold(root.Label, label) {
				return formatGuestRootPath(root.Label, sub), nil
			}
		}
		return "", toolrejection.RejectInvalidArguments("TOOL_ARGS_INVALID", map[string]any{"reason": "unknown root label: " + label, "tool": "command"})
	}
	if filepath.IsAbs(operand) {
		if scratchDir := strings.TrimSpace(tc.Host.SessionScratchDir); scratchDir != "" {
			if rel, ok := relWithinDir(scratchDir, operand); ok {
				return formatGuestRootPath(projectroot.VirtualScratchLabel, rel), nil
			}
		}
		if outputDir := strings.TrimSpace(tc.Host.SessionOutputDir); outputDir != "" {
			if rel, ok := relWithinDir(outputDir, operand); ok {
				return formatGuestRootPath(projectroot.VirtualOutputLabel, rel), nil
			}
		}
		for _, r := range tc.Source.Roots {
			if r.Outside || r.Path == "" {
				continue
			}
			dir, err := tools.CallerRootDir(tc, r)
			if err != nil {
				continue
			}
			if rel, ok := relWithinDir(dir, operand); ok {
				lbl := r.Label
				if lbl == "" {
					lbl = r.ID
				}
				return formatGuestRootPath(lbl, rel), nil
			}
		}
	}
	return operand, nil
}

func relWithinDir(base, candidate string) (string, bool) {
	cleanBase := filepath.Clean(base)
	cleanCand := filepath.Clean(candidate)
	if rel, err := filepath.Rel(cleanBase, cleanCand); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		if rel == "." {
			return "", true
		}
		return filepath.ToSlash(rel), true
	}
	canonBase := filepath.FromSlash(fspath.CanonicalPath(cleanBase))
	canonCand := filepath.FromSlash(fspath.CanonicalPath(cleanCand))
	if canonBase != "" && canonCand != "" {
		if rel, err := filepath.Rel(canonBase, canonCand); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			if rel == "." {
				return "", true
			}
			return filepath.ToSlash(rel), true
		}
	}
	return "", false
}

func formatGuestRootPath(label, rel string) string {
	prefix := pythonruntime.DefaultGuestWorkspaceMount + "/@" + label
	if rel == "" || rel == "." {
		return prefix
	}
	return prefix + "/" + rel
}

// bindPythonRootPolicy applies the same profile and project boundary as Command.
func bindPythonRootPolicy(authorityCtx context.Context, boundary *sandbox.Boundary, tc tools.ToolContext, toolName string, config pythondocuments.HostRootConfig) pythondocuments.HostRootConfig {
	if strings.TrimSpace(toolName) == "" {
		toolName = "command"
	}
	root := config.Dir
	profile := tc.ProfileID()
	canonicalRoot := fspath.CanonicalPath(root)
	scopeRoot := root
	scopePrefix := ""
	if branchRoot := tc.Source.WorkerBranchRoot; branchRoot != "" {
		scopeRoot = branchRoot
		scopePrefix, _ = filepath.Rel(branchRoot, root)
	}
	var readFilter sandbox.ReadFilter
	var filterErr error
	if boundary != nil {
		readFilter, filterErr = boundary.CompileReadFilter(authorityCtx, scopeRoot, profile)
	}
	// Runtime settlement may outlive the guest context. Keep the call's frozen
	// profile, document policy and turn scope when publishing its staged changes.
	authorityCtx = context.WithoutCancel(authorityCtx)
	if len(boundary.ReadGlobsForProfile(authorityCtx, profile)) != 0 {
		config.AdmitListLink = func(rel string) error {
			return boundary.AssertReadGlobs(authorityCtx, filepath.ToSlash(filepath.Join(scopePrefix, rel)), profile)
		}
	}
	config.AdmitPath = func(ctx context.Context, rel string, write, directory bool) error {
		if filterErr != nil {
			return filterErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if reject := tools.ValidateRootsCurrent(tc); reject != nil {
			return reject
		}
		abs := filepath.Join(root, filepath.FromSlash(rel))
		canonical := fspath.CanonicalPath(abs)
		rootRel, err := filepath.Rel(canonicalRoot, canonical)
		if err != nil || !filepath.IsLocal(rootRel) || fspath.CanonicalPath(root) != canonicalRoot {
			return fs.ErrPermission
		}
		for _, protected := range portablepython.DefaultProtectedPaths() {
			if confine.PathAtOrUnder(canonical, filepath.Join(canonicalRoot, filepath.FromSlash(protected))) {
				return fs.ErrPermission
			}
		}
		if confine.ControlPlanePathDenied(canonical, write, tc.Host.SessionScratchDir, tc.Host.SessionOutputDir) {
			return fs.ErrPermission
		}
		if err := tools.ValidateWorkerBranch(ctx, tc); err != nil {
			return err
		}
		scopeRel := filepath.ToSlash(filepath.Join(scopePrefix, rootRel))
		if write {
			if boundary != nil {
				if err := native.AssertToolWriteScope(authorityCtx, boundary, tc, scopeRoot, scopeRel, scopeRel, toolName); err != nil {
					return err
				}
			}
			if confine.ClassifyBlockedWrite(canonical).Kind != confine.WriteSubjectOrdinary {
				return fs.ErrPermission
			}
			if _, err := projectpaths.ResolveWrite(authorityCtx, boundary, tc, canonical); err != nil {
				return err
			}
		} else if readFilter != nil && !readFilter(scopeRel, directory) {
			return fs.ErrPermission
		}
		return tc.CheckPathPolicy(authorityCtx, canonical, write)
	}
	return config
}
