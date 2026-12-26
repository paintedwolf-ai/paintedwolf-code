package native

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/toolkit"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

// ExtractArchiveTool unpacks supported archives into a write-scoped directory.
type ExtractArchiveTool struct {
	Boundary *sandbox.Boundary
}

func (t *ExtractArchiveTool) Run(ctx context.Context, args map[string]any, tctx tools.ToolContext) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	archivePath, destPath, err := parseExtractArchiveArgs(args)
	if err != nil {
		return "", err
	}
	resp, err := t.Extract(ctx, ExtractInput{Archive: archivePath, Dest: destPath, Overwrite: true}, tctx)
	if err != nil {
		return "", err
	}
	raw, err := literaljson.Marshal(resp)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

// ExtractInput is one complete extraction. Format is "zip", "tar", "tar.gz",
// "tar.bz2", "tar.xz" or "tar.zst"; empty selects it from the archive name.
// Select, when set, admits entries by their confined name before
// StripComponents drops leading components; Flatten writes files under
// their base names and skips directories. Without Overwrite an existing
// destination file is skipped and reported.
type ExtractInput struct {
	Archive         string
	Dest            string
	Format          string
	StripComponents int
	Select          func(name string) bool
	Flatten         bool
	Overwrite       bool
}

// Extract writes each entry through the reviewed, recoverable stream door
// under the catalog's entry, byte and expansion-ratio ceilings, refusing
// traversal, links and governed destinations before they are written.
func (t *ExtractArchiveTool) Extract(ctx context.Context, in ExtractInput, tctx tools.ToolContext) (ExtractResult, error) {
	prof := tctx.ProfileID()
	displayArchive := in.Archive
	if filepath.IsAbs(in.Archive) && t.Boundary != nil {
		if resolved, err := projectpaths.ResolveRead(ctx, t.Boundary, tctx, in.Archive); err == nil {
			displayArchive = resolved.DisplayPath
		}
	}
	spec, err := resolveArchiveFormat(displayArchive, in.Format)
	if err != nil {
		return ExtractResult{}, err
	}
	archive, relArchive, size, err := t.loadArchive(ctx, tctx, in.Archive)
	if err != nil {
		return ExtractResult{}, err
	}
	budget, err := newExtractBudget(size)
	if err != nil {
		return ExtractResult{}, err
	}
	recordOrigins, err := evidence.BeginFileChanges(ctx)
	if err != nil {
		return ExtractResult{}, err
	}
	defer func() {
		if changes := budget.originChanges(archive.Abs); len(changes) > 0 {
			recordOrigins(changes...)
		}
	}()
	dest, relDest, err := t.prepareDest(ctx, tctx, in.Dest, prof, budget)
	if err != nil {
		return ExtractResult{}, err
	}
	sink := extractSink{ctx: ctx, tctx: tctx, dest: resolvedMutationTarget(dest), archiveAbs: archive.Abs, strip: in.StripComponents, overwrite: in.Overwrite, selected: in.Select, flatten: in.Flatten}
	err = spec.extract(sink, archive.EffectLocation(), budget, protectedEntryGuard)
	if err != nil {
		afterSuccessfulMutationResolved(ctx, tctx, dest)
		return ExtractResult{}, extractionFailure(err, relArchive, relDest, budget)
	}
	extracted := budget.extractedResults()
	resp := ExtractResult{Path: relArchive, Dest: relDest, Extracted: extracted, Entries: budget.entries, Bytes: budget.bytes, Skipped: budget.skipped}
	mutLocations := make([]mutationLocation, 0, max(1, len(extracted)))
	for _, e := range extracted {
		if p := strings.TrimSpace(e.Path); p != "" {
			loc := resolvedMutationLocation(dest)
			loc.scopeRel = filepath.ToSlash(filepath.Join(dest.ScopeRel, p))
			if dest.Abs != "" {
				loc.abs = filepath.Join(dest.Abs, filepath.FromSlash(p))
			}
			mutLocations = append(mutLocations, loc)
		}
	}
	if len(mutLocations) == 0 {
		mutLocations = append(mutLocations, resolvedMutationLocation(dest))
	}
	afterSuccessfulMutationLocations(ctx, tctx, mutLocations...)
	return resp, nil
}

// Failed extraction retains the paths and byte counts already committed.
func extractionFailure(cause error, archive, dest string, budget *extractBudget) error {
	reject := toolrejection.ToolReject{Code: policycode.ToolOwnerFailed}
	var original *toolrejection.ToolReject
	if errors.As(cause, &original) {
		reject = *original
	}
	data := make(map[string]any, len(reject.Data)+6)
	for key, value := range reject.Data {
		data[key] = value
	}
	if _, present := data["path"]; !present {
		data["path"] = archive
	}
	data["dest"] = dest
	data["extracted_entries"], data["extracted_bytes"] = budget.entries, budget.bytes
	paths := make([]string, 0, len(budget.made))
	for _, entry := range budget.made {
		if entry.auxiliary {
			continue
		}
		paths = append(paths, filepath.ToSlash(filepath.Join(dest, entry.rel)))
	}
	data["extracted_paths"] = paths
	sample := extractionPathSample(paths)
	data["extracted_paths_sample"] = sample
	data["extracted_paths_omitted"] = len(paths) - len(sample)
	data["extraction_started"] = true
	if original == nil {
		data["reason"] = cause.Error()
	}
	reject.BeforeEffect = !budget.hasEffect()
	reject.Data = data
	return errors.Join(&reject, cause)
}

// Recovery copy uses a bounded sample of the complete structured paths.
func extractionPathSample(paths []string) []string {
	const maxPaths, maxBytes = 10, 2048
	sample := make([]string, 0, min(len(paths), maxPaths))
	used := 0
	for _, path := range paths {
		if len(sample) == maxPaths || used+len(path) > maxBytes {
			break
		}
		sample = append(sample, path)
		used += len(path)
	}
	return sample
}

func parseExtractArchiveArgs(args map[string]any) (path, dest string, err error) {
	path, _ = args["path"].(string)
	dest, _ = args["dest"].(string)
	path = strings.TrimSpace(path)
	dest = strings.TrimSpace(dest)
	if path == "" {
		return "", "", toolkit.MissingArg("path")
	}
	if dest == "" {
		return "", "", toolkit.MissingArg("dest")
	}
	return path, dest, nil
}

func (t *ExtractArchiveTool) loadArchive(ctx context.Context, tctx tools.ToolContext, relPath string) (projectpaths.Resolved, string, int64, error) {
	if sandbox.HasParentTraversal(relPath) {
		return projectpaths.Resolved{}, "", 0, toolkit.PathEscapeReject(relPath)
	}
	resolved, err := projectpaths.ResolveRead(ctx, t.Boundary, tctx, relPath)
	if err != nil {
		return projectpaths.Resolved{}, "", 0, err
	}
	relSlash := filepath.ToSlash(resolved.DisplayPath)
	f, err := fseffect.OpenRead(resolved.EffectLocation())
	if err != nil {
		if os.IsNotExist(err) {
			return projectpaths.Resolved{}, "", 0, &toolrejection.ToolReject{Code: policycode.ExtractNotFound, Data: map[string]any{"path": relSlash}}
		}
		return projectpaths.Resolved{}, "", 0, fmt.Errorf("extract_archive %s: %w", relPath, err)
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return projectpaths.Resolved{}, "", 0, err
	}
	if info.IsDir() {
		return projectpaths.Resolved{}, "", 0, &toolrejection.ToolReject{Code: policycode.ExtractIsDirectory, Data: map[string]any{"path": relSlash}}
	}
	return resolved, relSlash, info.Size(), nil
}

func (t *ExtractArchiveTool) prepareDest(ctx context.Context, tctx tools.ToolContext, relPath, profileID string, budget *extractBudget) (projectpaths.Resolved, string, error) {
	if sandbox.HasParentTraversal(relPath) {
		return projectpaths.Resolved{}, "", toolkit.PathEscapeReject(relPath)
	}
	relSlash := filepath.ToSlash(relPath)
	resolved, err := assertExtractWritePath(ctx, t.Boundary, tctx, relPath, profileID)
	if err != nil {
		return projectpaths.Resolved{}, "", err
	}
	fullPath := resolved.Abs
	info, err := os.Lstat(fullPath)
	if err != nil {
		if os.IsNotExist(err) {
			created, mkErr := mkdirAgentPath(ctx, tctx, resolvedMutationTarget(resolved), 0o755)
			if created > 0 && budget != nil {
				budget.addAuxiliaryDir(relSlash, resolved.Abs)
			}
			if mkErr != nil {
				return projectpaths.Resolved{}, "", fmt.Errorf("extract dest %s: %w", relPath, mkErr)
			}
			return resolved, relSlash, nil
		}
		return projectpaths.Resolved{}, "", fmt.Errorf("extract dest %s: %w", relPath, err)
	}
	if !info.IsDir() {
		return projectpaths.Resolved{}, "", &toolrejection.ToolReject{
			Code: policycode.ExtractDestNotDir,
			Data: map[string]any{"dest": relSlash},
		}
	}
	return resolved, relSlash, nil
}

// protectedEntryGuard rejects governed archive destinations.
func protectedEntryGuard(relEntry, absTarget string) error {
	if class, denied := tools.IsGitInternalsWritePath(relEntry); denied {
		return &toolrejection.ToolReject{
			Code: policycode.GitInternalsWriteDenied,
			Data: map[string]any{
				"path":  filepath.ToSlash(relEntry),
				"class": class,
			},
		}
	}
	return nil
}

func assertExtractWritePath(
	ctx context.Context,
	boundary *sandbox.Boundary,
	tctx tools.ToolContext,
	relPath, profileID string,
) (projectpaths.Resolved, error) {
	return assertWritePath(ctx, boundary, tctx, relPath, profileID, "extract_archive", func(path string) error {
		return &toolrejection.ToolReject{Code: policycode.ExtractPathDenied, Data: map[string]any{"path": path}}
	})
}
