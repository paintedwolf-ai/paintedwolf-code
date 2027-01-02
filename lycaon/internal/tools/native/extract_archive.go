package native

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/pathrule"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/sourceview"
	"github.com/lycaon/lycaon/internal/tools/native/toolkit"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

// ExtractArchiveTool unpacks supported archives into a write-scoped directory.
type ExtractArchiveTool struct {
	Boundary *sandbox.Boundary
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
	Memory          *toolcontract.ProgramMemory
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
	dest, missing, err := t.resolveDest(ctx, tctx, in.Dest, prof)
	if err != nil {
		return ExtractResult{}, err
	}
	folder := &extractFolder{missing: missing}
	sink := &extractSink{ctx: ctx, tctx: tctx, dest: resolvedMutationTarget(dest), folder: folder, archiveAbs: archive.Abs, strip: in.StripComponents, overwrite: in.Overwrite, selected: in.Select, flatten: in.Flatten}
	if err = reviewEntries(sink, spec, archive, size, in.Memory); err != nil {
		return ExtractResult{}, err
	}
	tctx = sink.tctx
	relDest := filepath.ToSlash(in.Dest)
	folder.make = func() error { return makeDest(ctx, tctx, dest, relDest, budget) }
	err = spec.extract(*sink, archive.EffectLocation(), budget, protectedEntryGuard)
	if err == nil {
		err = folder.ensure() // for an archive that wrote no entry
	}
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

func (t *ExtractArchiveTool) loadArchive(ctx context.Context, tctx tools.ToolContext, relPath string) (projectpaths.Resolved, string, int64, error) {
	if sandbox.HasParentTraversal(relPath) {
		return projectpaths.Resolved{}, "", 0, toolkit.PathEscapeReject(relPath)
	}
	resolved, err := projectpaths.ResolveRead(ctx, t.Boundary, tctx, relPath)
	if err != nil {
		return projectpaths.Resolved{}, "", 0, err
	}
	relSlash := filepath.ToSlash(resolved.DisplayPath)
	f, err := resolved.OpenRead(ctx, tctx, nil)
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

// resolveDest finds the destination folder and reports whether it is missing.
func (t *ExtractArchiveTool) resolveDest(ctx context.Context, tctx tools.ToolContext, relPath, profileID string) (projectpaths.Resolved, bool, error) {
	if sandbox.HasParentTraversal(relPath) {
		return projectpaths.Resolved{}, false, toolkit.PathEscapeReject(relPath)
	}
	resolved, err := assertExtractWritePath(ctx, t.Boundary, tctx, relPath, profileID)
	if err != nil {
		return projectpaths.Resolved{}, false, err
	}
	info, err := os.Lstat(resolved.Abs)
	if os.IsNotExist(err) {
		return resolved, true, nil
	}
	if err != nil {
		return projectpaths.Resolved{}, false, fmt.Errorf("extract dest %s: %w", relPath, err)
	}
	if !info.IsDir() {
		return projectpaths.Resolved{}, false, &toolrejection.ToolReject{
			Code: policycode.ExtractDestNotDir,
			Data: map[string]any{"dest": filepath.ToSlash(relPath)},
		}
	}
	return resolved, false, nil
}

func makeDest(ctx context.Context, tctx tools.ToolContext, dest projectpaths.Resolved, relSlash string, budget *extractBudget) error {
	created, err := mkdirAgentPath(ctx, tctx, resolvedMutationTarget(dest), nil)
	if created > 0 {
		budget.addAuxiliaryDir(relSlash, dest.Abs)
	}
	if err != nil {
		return fmt.Errorf("extract dest %s: %w", relSlash, err)
	}
	return nil
}

// reviewEntries settles the path rules for every entry before the first is
// written, and checks the files that the entries replace. It reads the archive
// once more, within the same limits; what ends that reading also ends the
// extraction, which reports it.
func reviewEntries(sink *extractSink, spec archiveFormatEntry, archive projectpaths.Resolved, size int64, memory *toolcontract.ProgramMemory) error {
	closed := pathrule.Close(sink.tctx.Files.PathRules)
	_, held := closed.At(sink.dest.Abs, pathrule.Write)
	ruled := held || closed.Below(sink.dest.Abs)
	replaces := sink.overwrite && len(sourceview.KnownFilesUnder(sink.ctx, sink.tctx, sink.dest.Abs)) > 0
	survey := &extractSurvey{seen: map[string]bool{}}
	if ruled || replaces {
		budget, err := newExtractBudget(size)
		if err != nil {
			return err
		}
		if sink.folder.missing {
			survey.add(sink.dest, false)
		}
		sink.survey = survey
		err = spec.extract(*sink, archive.EffectLocation(), budget, protectedEntryGuard)
		sink.survey = nil
		if err != nil && sink.ctx.Err() != nil {
			return err
		}
	}
	if ruled {
		tctx, err := ReviewRuledChanges(sink.ctx, sink.tctx, memory, survey.changes)
		if err != nil {
			return err
		}
		sink.tctx = tctx
	}
	if !sink.overwrite {
		return nil
	}
	var err error
	sink.checked, err = checkTaken(sink.ctx, sink.tctx, memory, taking{only: survey.seen}, sink.dest)
	return err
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
