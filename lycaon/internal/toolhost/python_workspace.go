package toolhost

import (
	"context"
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/scratchexport"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

// buildPythonRoots constructs HostRootConfigs and host-spelled RootSpecs from
// the caller's immutable PythonLayout.
func buildPythonRoots(ctx context.Context, boundary *sandbox.Boundary, tc tools.ToolContext, layout projectpaths.PythonLayout, outputReject *toolrejection.ToolReject) ([]pythondocuments.HostRootConfig, []pythondocuments.RootSpec) {
	roots := make([]pythondocuments.HostRootConfig, 0, len(layout.Usable))
	specs := make([]pythondocuments.RootSpec, 0, len(layout.Usable))
	for _, entry := range layout.Usable {
		dir := filepath.FromSlash(entry.LogicalDir)
		cfg := pythondocuments.HostRootConfig{
			ID:       entry.RootID,
			Branch:   entry.Branch,
			Dir:      dir,
			ReadOnly: entry.ReadOnly,
		}
		if entry.Kind == projectpaths.PythonMountProject {
			cfg = bindPythonRootPolicy(ctx, boundary, tc, cfg)
		}
		if entry.Kind == projectpaths.PythonMountOutput {
			cfg.AdmitPath = func(readCtx context.Context, rel string, write, _ bool) error {
				if outputReject != nil {
					return outputReject
				}
				if write {
					return nil
				}
				// The files stay for the program that started this Python run.
				return projectpaths.PresentPythonOutput(readCtx, ctx, tc, rel)
			}
		}
		if entry.Kind == projectpaths.PythonMountScratch {
			cleanScratch := filepath.Clean(dir)
			metaDir := strings.TrimSpace(tc.Host.SessionScratchExportMetaDir)
			sessionID := strings.TrimSpace(tc.Identity.SessionID)
			scratchExport := tc.Host.ScratchExport
			out := tc.Effects.Out
			cfg.AdmitPath = func(readCtx context.Context, rel string, write, directory bool) error {
				if write || directory || strings.TrimSpace(rel) == "" {
					return nil
				}
				evidence.ReportContentFlow(readCtx, evidence.ContentFlow{
					Source: filepath.Join(cleanScratch, filepath.FromSlash(rel)),
				})
				if scratchExport == nil || metaDir == "" || sessionID == "" {
					return nil
				}
				assessment, err := scratchExport.Inspect(metaDir, cleanScratch, sessionID, rel, true)
				if err != nil {
					return err
				}
				isExternal := (assessment.Found || assessment.PendingIntent) &&
					(assessment.ExternalUntrusted ||
						assessment.Custody == scratchexport.CustodyExternal ||
						assessment.Custody == scratchexport.CustodyMixed ||
						assessment.PendingIntent)
				if isExternal && out != nil && strings.TrimSpace(out.RetrievedFrom) == "" {
					if len(assessment.SourceURLs) > 0 {
						out.RetrievedFrom = assessment.SourceURLs[0]
					} else {
						sourceTool := strings.TrimSpace(assessment.Record.SourceTool)
						if sourceTool == "" {
							sourceTool = "unknown"
						}
						custody := string(assessment.Custody)
						if custody == "" {
							custody = string(scratchexport.CustodyExternal)
						}
						out.RetrievedFrom = fmt.Sprintf("scratch-export:%s:%s", sourceTool, custody)
					}
				}
				return nil
			}
		}
		roots = append(roots, cfg)
		specs = append(specs, pythondocuments.RootSpec{
			ID:          entry.RootID,
			Label:       entry.Label,
			Branch:      entry.Branch,
			GuestPath:   entry.LogicalDir,
			PhysicalDir: entry.PhysicalDir,
			Folding:     layeredfs.ProbeNameFolding(dir),
			Default:     entry.Active,
			ReadOnly:    entry.ReadOnly,
		})
	}
	return roots, specs
}

// pythonUsableFolderVars returns the invocation's usable document variables
// with the active folder first, derived from the invocation's PythonLayout.
func pythonUsableFolderVars(layout projectpaths.PythonLayout) []string {
	if len(layout.Usable) == 0 {
		return nil
	}
	out := make([]string, 0, len(layout.Usable))
	seen := make(map[string]struct{}, len(layout.Usable))
	add := func(v string) {
		v = strings.TrimSpace(v)
		if v == "" {
			return
		}
		if _, dup := seen[v]; dup {
			return
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}
	if layout.DefaultEntry != nil {
		add(layout.DefaultEntry.Variable)
	}
	for _, entry := range layout.Usable {
		if entry.Active {
			add(entry.Variable)
		}
	}
	for _, entry := range layout.Usable {
		add(entry.Variable)
	}
	return out
}

// bindPythonRootPolicy applies the same profile and project boundary as Command.
func bindPythonRootPolicy(authorityCtx context.Context, boundary *sandbox.Boundary, tc tools.ToolContext, config pythondocuments.HostRootConfig) pythondocuments.HostRootConfig {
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
				if err := native.AssertToolWriteScope(authorityCtx, boundary, tc, scopeRoot, scopeRel, scopeRel, "python"); err != nil {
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
