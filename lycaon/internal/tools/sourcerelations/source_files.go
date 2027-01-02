package sourcerelations

import (
	"context"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
	"github.com/lycaon/lycaon/pkg/api"
)

var (
	sourceFilesPage      = 500
	sourceFilesEffectCap = 20000
)

func (b *rootBinder) readSourceFiles(ctx context.Context, req recordrelations.Request) ([]recordrelations.SourceFilesRow, []recordrelations.Incomplete, error) {
	var rowWindows [][]string
	return readWithWindowGaps(ctx, b, func(view *rootBinder) ([]recordrelations.SourceFilesRow, []recordrelations.Incomplete, error) {
		return view.fileRows(ctx, req, &rowWindows)
	}, func(rows []recordrelations.SourceFilesRow, open map[string]bool) {
		for i := range rows {
			if i >= len(rowWindows) {
				break
			}
			for _, wid := range rowWindows[i] {
				if open[wid] {
					rows[i].Settled = 0
					break
				}
			}
		}
	})
}

func (b *rootBinder) fileRows(ctx context.Context, req recordrelations.Request, rowWindows *[][]string) ([]recordrelations.SourceFilesRow, []recordrelations.Incomplete, error) {
	pathFilter, _ := req.Equal["path"].(string)
	floor, known, err := b.sessionFloor(ctx)
	if err != nil {
		return nil, nil, err
	}
	if !known {
		return nil, []recordrelations.Incomplete{unrecorded(b.label())}, nil
	}
	effects, full, err := b.effectsAfter(ctx, floor)
	if err != nil {
		return nil, nil, err
	}
	var gaps []recordrelations.Incomplete
	if !full {
		gaps = append(gaps, recordrelations.Incomplete{Reason: recordrelations.ReasonBudget, Subject: b.label(), Count: 1})
	}

	type fileAgg struct {
		fileID    string
		path      string
		newest    sourceledger.Effect
		oldest    sourceledger.Effect
		count     int64
		windowIDs []string
	}
	byFile := make(map[string]*fileAgg, len(effects))
	byPath := make(map[string]*fileAgg, len(effects))
	order := make([]string, 0, len(effects))
	for _, eff := range effects {
		if eff.RootID != b.cfg.Root.ID {
			continue
		}
		agg, seen := byFile[eff.FileID]
		if !seen {
			relPath := eff.Path
			head, err := b.cfg.History.Files.ResolveHeadByFile(ctx, b.cfg.ProjectID, eff.BranchID, eff.FileID)
			if err != nil && !isHistoryMissing(err) {
				return nil, nil, fmt.Errorf("source_files head: %w", err)
			}
			if err == nil && head.State != api.SourceVersionStateAbsent && head.RootID == b.cfg.Root.ID && head.Path != "" {
				relPath = head.Path
			}
			// A file deleted from this path and made again is one changed path.
			if later := byPath[relPath]; later != nil {
				later.count++
				if eff.CommandWindowID != "" {
					later.windowIDs = append(later.windowIDs, eff.CommandWindowID)
				}
				byFile[eff.FileID] = later
				continue
			}
			var windowIDs []string
			if eff.CommandWindowID != "" {
				windowIDs = []string{eff.CommandWindowID}
			}
			agg = &fileAgg{
				fileID:    eff.FileID,
				path:      relPath,
				newest:    eff,
				oldest:    eff,
				count:     1,
				windowIDs: windowIDs,
			}
			byFile[eff.FileID] = agg
			byPath[relPath] = agg
			order = append(order, eff.FileID)
		} else {
			agg.count++
			if eff.FileID == agg.fileID {
				agg.oldest = eff
			}
			if eff.CommandWindowID != "" {
				agg.windowIDs = append(agg.windowIDs, eff.CommandWindowID)
			}
		}
	}

	readable, err := b.cfg.Readable(ctx)
	if err != nil {
		return nil, nil, err
	}
	recordedPaths := make(map[string]bool, len(order))
	rows := make([]recordrelations.SourceFilesRow, 0, len(order))
	hidden := pathFilter != "" && !readable(pathFilter)
	for _, fileID := range order {
		agg := byFile[fileID]
		recordedPaths[agg.path] = true
		if pathFilter != "" && agg.path != pathFilter {
			continue
		}
		if !readable(agg.path) {
			hidden = true
			continue
		}
		baseline, err := pathBaselineVersion(ctx, b.cfg.History.Files, b.cfg.ProjectID, b.cfg.Branch, b.cfg.Root.ID, agg.path, floor, agg.oldest.BeforeVersionID)
		if err != nil {
			return nil, nil, fmt.Errorf("source_files baseline: %w", err)
		}
		row, err := b.buildSourceFileRow(ctx, agg.fileID, agg.path, agg.newest, baseline, readable, agg.count)
		if err != nil {
			return nil, nil, err
		}
		rows = append(rows, row)
		*rowWindows = append(*rowWindows, agg.windowIDs)
	}

	comparedTree := b.comparesTree()
	if comparedTree {
		unrecRows, hiddenRows, err := b.workerUnrecordedFileRows(ctx, pathFilter, effects, recordedPaths, readable)
		if err != nil {
			treeGaps, err := treeGap(ctx, err, b.label())
			if err != nil {
				return nil, nil, err
			}
			gaps = append(gaps, treeGaps...)
		}
		rows = append(rows, unrecRows...)
		hidden = hidden || hiddenRows
	}
	if hidden {
		gaps = append(gaps, b.withheld())
	} else if pathFilter != "" && len(rows) == 0 && !comparedTree {
		unrecordedPath, err := b.pathGap(ctx, pathFilter)
		if err != nil {
			return nil, nil, err
		}
		gaps = append(gaps, unrecordedPath...)
	}
	return rows, gaps, nil
}

// effectsAfter pages every effect past the floor, newest first. It reports
// false when the session changed more than one read may hold.
func (b *rootBinder) effectsAfter(ctx context.Context, floor int64) ([]sourceledger.Effect, bool, error) {
	branches := map[string]sourcebranch.ID{b.cfg.Root.ID: b.cfg.Branch}
	if b.comparesTree() {
		// A file that left this root is recorded where it arrived.
		for _, root := range b.cfg.AllRoots {
			branches[root.ID] = b.cfg.Branch
		}
	}
	var out []sourceledger.Effect
	for through := int64(0); len(out) < sourceFilesEffectCap; through = out[len(out)-1].Ordinal - 1 {
		page, err := b.cfg.History.Files.EffectsBetweenOnBranch(ctx, b.cfg.ProjectID, branches, floor, through, sourceFilesPage)
		if err != nil {
			return nil, false, fmt.Errorf("source_files effects: %w", err)
		}
		out = append(out, page...)
		if len(page) < sourceFilesPage || out[len(out)-1].Ordinal-1 <= floor {
			return out, true, nil
		}
	}
	return out, false, nil
}

func (b *rootBinder) buildSourceFileRow(
	ctx context.Context,
	fileID, relPath string,
	newest sourceledger.Effect,
	baselineVID string,
	readable func(string) bool,
	count int64,
) (recordrelations.SourceFilesRow, error) {
	branchStr := b.cfg.Branch.String()
	var headVID, tipSHA string
	var tipState api.SourceVersionState
	head, err := b.cfg.History.Files.ResolveHeadByFile(ctx, b.cfg.ProjectID, b.cfg.Branch, fileID)
	if err == nil {
		headVID = head.VersionID
		tipState = head.State
		tipSHA = shortSHA(head.SHA256)
	} else if !isHistoryMissing(err) {
		return recordrelations.SourceFilesRow{}, fmt.Errorf("source_files head: %w", err)
	}
	currentVID := newest.AfterVersionID
	if currentVID == "" {
		currentVID = headVID
	}
	stored, err := b.storedVersions(ctx, []string{headVID, baselineVID})
	if err != nil {
		return recordrelations.SourceFilesRow{}, err
	}
	baselineSelector, baselineRel := VersionSelectorBaseline, relPath
	if from := stored[baselineVID].Path; from != "" && from != relPath {
		// The baseline of a moved file is read by its version, at its old path.
		baselineSelector, baselineRel = baselineVID, from
	}
	var baselinePath *string
	if readable(baselineRel) {
		baselinePath = b.storedVersionPath(stored, baselineVID, baselineSelector, baselineRel)
	}
	return recordrelations.SourceFilesRow{
		RootId:            b.cfg.Root.ID,
		Path:              relPath,
		Branch:            optString(branchStr),
		CurrentVersionId:  optString(currentVID),
		HeadVersionId:     optString(headVID),
		BaselineVersionId: optString(baselineVID),
		TipState:          optString(tipState),
		TipSha25612:       optString(tipSHA),
		HeadPath:          b.storedVersionPath(stored, headVID, VersionSelectorHead, relPath),
		BaselinePath:      baselinePath,
		LastActor:         optString(string(newest.ActorClassFor(b.cfg.SessionID))),
		ChangeCount:       count,
		Unrecorded:        0,
		Settled:           1,
	}, nil
}

// workerUnrecordedFileRows lists what the worker's folder changed without a
// record.
func (b *rootBinder) workerUnrecordedFileRows(
	ctx context.Context,
	pathFilter string,
	effects []sourceledger.Effect,
	recordedPaths map[string]bool,
	readable func(string) bool,
) (rows []recordrelations.SourceFilesRow, hidden bool, err error) {
	compare, cancel := b.treeContext(ctx)
	defer cancel()
	changes, err := awaitTree(compare, func(ctx context.Context) ([]workspacebaseline.Change, error) {
		return b.cfg.History.Tree.TreeChanges(ctx, b.cfg.WorkerTree)
	})
	if err != nil {
		return nil, false, err
	}
	recorded := b.recordedKeys(effects)
	covered, err := b.coveredByMoves(compare, effects, changes, recorded)
	if err != nil {
		return nil, false, err
	}
	branchStr := b.cfg.Branch.String()
	for _, ch := range changes {
		rootID, rel := splitBaselineKey(b.cfg.AllRoots, b.cfg.Root, ch.Path)
		if rootID != b.cfg.Root.ID {
			continue
		}
		if recordedPaths[rel] || recorded[ch.Path] || covered[ch.Path] {
			continue
		}
		if pathFilter != "" && rel != pathFilter {
			continue
		}
		if !readable(rel) {
			hidden = true
			continue
		}
		tipState := api.SourceVersionStateContent
		if ch.Kind == workspacebaseline.ChangeDeleted {
			tipState = api.SourceVersionStateAbsent
		}
		rows = append(rows, recordrelations.SourceFilesRow{
			RootId:      b.cfg.Root.ID,
			Path:        rel,
			Branch:      optString(branchStr),
			TipState:    optString(tipState),
			LastActor:   optString(string(sourceledger.ActorUnknown)),
			ChangeCount: 0,
			Unrecorded:  1,
			Settled:     1,
		})
	}
	return rows, hidden, nil
}

func splitBaselineKey(roots []projectroot.RootRef, thisRoot projectroot.RootRef, key string) (string, string) {
	for _, r := range roots {
		if r.IsPrimary || r.Label == "" {
			continue
		}
		if rest, ok := strings.CutPrefix(key, "@"+r.Label+"/"); ok {
			return r.ID, rest
		}
	}
	if thisRoot.IsPrimary {
		return thisRoot.ID, key
	}
	for _, r := range roots {
		if r.IsPrimary {
			return r.ID, key
		}
	}
	return thisRoot.ID, key
}
