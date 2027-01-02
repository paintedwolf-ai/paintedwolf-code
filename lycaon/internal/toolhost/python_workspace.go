package toolhost

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/internal/tools/sourcerelations"
)

// buildPythonRoots constructs HostRootConfigs and host-spelled RootSpecs from
// the caller's immutable PythonLayout.
func buildPythonRoots(ctx context.Context, boundary *sandbox.Boundary, tc tools.ToolContext, layout projectpaths.PythonLayout, protected *pythonProtectedPaths) ([]pythondocuments.HostRootConfig, []pythondocuments.RootSpec) {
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
			cfg = bindPythonRootPolicy(ctx, boundary, tc, cfg, protected)
		}
		var materialize func(context.Context, string) error
		if entry.Kind == projectpaths.PythonMountOutput {
			materialize = versionFileMaterializer(boundary, tc)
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
			Materialize: materialize,
		})
	}
	return roots, specs
}

// versionFileMaterializer writes a retained version file under the output
// folder when a guest first reads it.
func versionFileMaterializer(boundary *sandbox.Boundary, tc tools.ToolContext) func(context.Context, string) error {
	return func(ctx context.Context, rel string) error {
		_, cleanRel, kind := sourcerelations.ClassifyVersionPath(rel)
		if kind == sourcerelations.VersionPathOutside {
			return nil
		}
		if kind == sourcerelations.VersionPathReserved {
			return fs.ErrNotExist
		}
		auth := sourcerelations.ResolveVersionAuthority(ctx, boundary, tc)
		_, _, err := sourcerelations.MaterializeVersionFile(ctx, tc, auth, tc.Host.SessionOutputDir, cleanRel)
		var refused *toolrejection.ToolReject
		if errors.As(err, &refused) {
			return fmt.Errorf("%w: %w", fs.ErrPermission, err)
		}
		if lost, ok := sourcerelations.IsVersionNotRetained(err); ok {
			lost.Report(tc)
		}
		return err
	}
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
func bindPythonRootPolicy(authorityCtx context.Context, boundary *sandbox.Boundary, tc tools.ToolContext, config pythondocuments.HostRootConfig, protected *pythonProtectedPaths) pythondocuments.HostRootConfig {
	root := config.Dir
	profile := tc.ProfileID()
	canonicalRoot := fspath.CanonicalPath(root)
	scopeRoot := root
	scopePrefix := ""
	if branchRoot := tc.Source.WorkerBranchRoot; branchRoot != "" {
		scopeRoot = branchRoot
		scopePrefix, _ = filepath.Rel(branchRoot, root)
	}
	var readScope sandbox.CompiledReadScope
	var filterErr error
	if boundary != nil {
		readScope, filterErr = boundary.CompileReadScope(authorityCtx, scopeRoot, profile)
	}
	// Runtime settlement may outlive the guest context. Keep the call's frozen
	// profile, document policy and turn scope when publishing its staged changes.
	authorityCtx = context.WithoutCancel(authorityCtx)
	if boundary.ReadScopeRestricted(authorityCtx, profile) {
		config.AdmitListLink = func(rel string) error {
			return boundary.AssertReadGlobs(authorityCtx, filepath.ToSlash(filepath.Join(scopePrefix, rel)), profile)
		}
	}
	config.AdmitText = func(rel string) error {
		// ReviewRead answers for the file when it opens, and can ask.
		if tc.Files.FileReadReview != nil {
			return nil
		}
		err := projectpaths.AdmitRuledRead(tc, filepath.Join(root, filepath.FromSlash(rel)))
		var ruled *projectpaths.PathRuleError
		if errors.As(err, &ruled) {
			projectpaths.RecordLeftOut(tc.Effects.Out, ruled)
		}
		return err
	}
	config.AdmitPath = func(ctx context.Context, rel string, use pythondocuments.PathUse, directory bool) error {
		write := use == pythondocuments.PathWrite || use == pythondocuments.PathRemove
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
		if !protected.admits(canonicalRoot, rel, canonical, use, directory) {
			return fs.ErrPermission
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
			if use == pythondocuments.PathRemove && protected.removesWithRepository(canonical) {
				return tc.CheckPathPolicy(authorityCtx, canonical, write)
			}
			if _, err := projectpaths.ResolveWrite(authorityCtx, boundary, tc, canonical); err != nil {
				return err
			}
		} else if readScope.Profile != nil && !readScope.Profile(scopeRel, directory) {
			return fs.ErrPermission
		}
		return tc.CheckPathPolicy(authorityCtx, canonical, write)
	}
	return config
}
