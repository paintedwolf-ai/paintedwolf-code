package sourcerelations

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
	"github.com/lycaon/lycaon/pkg/api"
)

const sourceFilesEffectCap = 400

func (b *rootBinder) readSourceFiles(ctx context.Context, req recordrelations.Request) ([]recordrelations.SourceFilesRow, error) {
	pathFilter, _ := req.Equal["path"].(string)
	floor, known, err := b.sessionFloor(ctx)
	if err != nil {
		return nil, err
	}
	if !known {
		return nil, nil
	}
	_, beforeRead := b.settleWait(ctx)
	rootBranches := map[string]sourcebranch.ID{b.cfg.Root.ID: b.cfg.Branch}
	effects, err := b.cfg.History.Files.EffectsBetweenOnBranch(ctx, b.cfg.ProjectID, rootBranches, floor, 0, sourceFilesEffectCap+1)
	if err != nil {
		return nil, fmt.Errorf("source_files effects: %w", err)
	}
	afterRead := []sourceledger.SessionWindow(nil)
	if b.cfg.History.Windows != nil {
		afterRead = b.cfg.History.Windows.OpenSessionWindows(b.cfg.ProjectID, b.cfg.SessionID)
	}
	openWin := make(map[string]bool, len(beforeRead)+len(afterRead))
	for _, w := range beforeRead {
		openWin[w.ID] = true
	}
	for _, w := range afterRead {
		openWin[w.ID] = true
	}
	if len(effects) > sourceFilesEffectCap {
		effects = effects[:sourceFilesEffectCap]
	}

	type fileAgg struct {
		fileID  string
		path    string
		newest  sourceledger.Effect
		oldest  sourceledger.Effect
		count   int64
		settled bool
	}
	byFile := make(map[string]*fileAgg, len(effects))
	order := make([]string, 0, len(effects))
	for _, eff := range effects {
		if eff.RootID != b.cfg.Root.ID {
			continue
		}
		agg, seen := byFile[eff.FileID]
		if !seen {
			relPath := eff.Path
			head, err := b.cfg.History.Files.ResolveHeadByFile(ctx, b.cfg.ProjectID, eff.BranchID, eff.FileID)
			if err == nil && head.State != "absent" && head.RootID == b.cfg.Root.ID && head.Path != "" {
				relPath = head.Path
			}
			settled := true
			if eff.CommandWindowID != "" && openWin[eff.CommandWindowID] {
				settled = false
			}
			agg = &fileAgg{
				fileID:  eff.FileID,
				path:    relPath,
				newest:  eff,
				oldest:  eff,
				count:   1,
				settled: settled,
			}
			byFile[eff.FileID] = agg
			order = append(order, eff.FileID)
		} else {
			agg.count++
			agg.oldest = eff
			if eff.CommandWindowID != "" && openWin[eff.CommandWindowID] {
				agg.settled = false
			}
		}
	}

	recordedPaths := make(map[string]bool, len(order))
	rows := make([]recordrelations.SourceFilesRow, 0, len(order))
	for _, fileID := range order {
		agg := byFile[fileID]
		recordedPaths[agg.path] = true
		if agg.newest.FromPath != "" {
			recordedPaths[agg.newest.FromPath] = true
		}
		if pathFilter != "" && agg.path != pathFilter {
			continue
		}
		row := b.buildSourceFileRow(ctx, agg.fileID, agg.path, agg.newest, agg.oldest, agg.count, agg.settled)
		rows = append(rows, row)
	}

	if b.cfg.WorkspaceKind == api.SourceWorkspaceKindWorker && b.cfg.History.Tree != nil {
		unrecRows, err := b.workerUnrecordedFileRows(ctx, pathFilter, recordedPaths)
		if err == nil {
			rows = append(rows, unrecRows...)
		}
	}
	return rows, nil
}

func (b *rootBinder) buildSourceFileRow(
	ctx context.Context,
	fileID, relPath string,
	newest, oldest sourceledger.Effect,
	count int64,
	settled bool,
) recordrelations.SourceFilesRow {
	branchStr := b.cfg.Branch.String()
	var headVID, tipState, tipSHA string
	head, err := b.cfg.History.Files.ResolveHeadByFile(ctx, b.cfg.ProjectID, b.cfg.Branch, fileID)
	if err == nil {
		headVID = head.VersionID
		tipState = head.State
		tipSHA = shortSHA(head.SHA256)
	} else if !errors.Is(err, sourceledger.ErrHistoryNotFound) {
		headVID = newest.AfterVersionID
	}
	currentVID := newest.AfterVersionID
	if currentVID == "" {
		currentVID = headVID
	}
	baselineVID := oldest.BeforeVersionID
	var headPath, baselinePath *string
	if headVID != "" {
		headPath = b.retainedVersionPath(ctx, headVID, VersionSelectorHead, relPath)
	}
	if baselineVID != "" {
		baselinePath = b.retainedVersionPath(ctx, baselineVID, VersionSelectorBaseline, relPath)
	}
	settledInt := int64(0)
	if settled {
		settledInt = 1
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
		HeadPath:          headPath,
		BaselinePath:      baselinePath,
		LastActor:         optString(string(newest.ActorClassFor(b.cfg.SessionID))),
		ChangeCount:       count,
		Unrecorded:        0,
		Settled:           settledInt,
	}
}

func (b *rootBinder) workerUnrecordedFileRows(
	ctx context.Context,
	pathFilter string,
	recordedPaths map[string]bool,
) ([]recordrelations.SourceFilesRow, error) {
	budget := b.cfg.TreeBudget
	if budget == 0 {
		budget = sourceledger.WindowSettleBudget
	}
	tctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	changes, err := b.cfg.History.Tree.TreeChanges(tctx, b.cfg.WorkerTree)
	if err != nil {
		return nil, err
	}
	branchStr := b.cfg.Branch.String()
	var out []recordrelations.SourceFilesRow
	for _, ch := range changes {
		rootID, rel, ok := splitBaselineKey(b.cfg.AllRoots, b.cfg.Root, ch.Path)
		if !ok || rootID != b.cfg.Root.ID {
			continue
		}
		if recordedPaths[rel] {
			continue
		}
		if pathFilter != "" && rel != pathFilter {
			continue
		}
		tipState := "content"
		if ch.Kind == workspacebaseline.ChangeDeleted {
			tipState = "absent"
		}
		out = append(out, recordrelations.SourceFilesRow{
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
	return out, nil
}

func splitBaselineKey(roots []projectroot.RootRef, thisRoot projectroot.RootRef, key string) (string, string, bool) {
	for _, r := range roots {
		if r.IsPrimary || r.Label == "" {
			continue
		}
		if rest, ok := strings.CutPrefix(key, "@"+r.Label+"/"); ok {
			return r.ID, rest, true
		}
	}
	if thisRoot.IsPrimary {
		return thisRoot.ID, key, true
	}
	for _, r := range roots {
		if r.IsPrimary {
			return r.ID, key, true
		}
	}
	return thisRoot.ID, key, true
}
