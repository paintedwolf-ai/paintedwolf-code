package sourcerelations

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/linediff"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
	"github.com/lycaon/lycaon/pkg/api"
)

func (b *rootBinder) readSourceDiff(ctx context.Context, req recordrelations.Request) ([]recordrelations.SourceDiffRow, []recordrelations.Incomplete, error) {
	return readWithWindowGaps(ctx, b, func(view *rootBinder) ([]recordrelations.SourceDiffRow, []recordrelations.Incomplete, error) {
		return view.diffRows(ctx, req)
	}, nil)
}

func (b *rootBinder) diffRows(ctx context.Context, req recordrelations.Request) ([]recordrelations.SourceDiffRow, []recordrelations.Incomplete, error) {
	relPath, _ := req.Equal["path"].(string)
	baseSel, _ := req.Equal["base_version_id"].(string)
	headSel, _ := req.Equal["head_version_id"].(string)
	baseSel = strings.TrimSpace(baseSel)
	headSel = strings.TrimSpace(headSel)
	if relPath == "" {
		return nil, nil, &recordrelations.FilterRequiredError{Relation: recordrelations.SourceDiff, Column: "path"}
	}
	readable, err := b.cfg.Readable(ctx)
	if err != nil {
		return nil, nil, err
	}
	if !readable(relPath) {
		return nil, []recordrelations.Incomplete{b.withheld()}, nil
	}
	if b.cfg.History.Comparison == nil {
		return nil, []recordrelations.Incomplete{{Reason: recordrelations.ReasonLedgerUnavailable, Subject: relPath, Count: 1}}, nil
	}

	compare, cancel := b.treeContext(ctx)
	defer cancel()
	base, head := diffSelectorOf(baseSel), diffSelectorOf(headSel)
	if base != "" && base == head {
		return nil, nil, nil
	}
	if b.comparesTree() && base != "" && head != "" {
		rows, gaps, answered, err := b.workerDiff(compare, ctx, req, relPath, base == VersionSelectorHead, readable)
		if err != nil || answered {
			return rows, gaps, err
		}
	}
	return b.recordedDiff(compare, ctx, req, relPath, baseSel, headSel, readable)
}

// comparesTree reports whether the reader works in a folder of its own, whose
// state at the start is kept.
func (b *rootBinder) comparesTree() bool {
	return b.cfg.WorkspaceKind == api.SourceWorkspaceKindWorker && b.cfg.History.Tree != nil
}

// recordedDiff compares two recorded versions of a file, or one with the file as
// it is now.
func (b *rootBinder) recordedDiff(compare, ctx context.Context, req recordrelations.Request, relPath, baseSel, headSel string, readable func(string) bool) ([]recordrelations.SourceDiffRow, []recordrelations.Incomplete, error) {
	baseVID, err := b.resolveDiffSelector(ctx, relPath, baseSel, readable)
	if err != nil {
		return unresolvedDiff(relPath, err)
	}
	headVID, err := b.resolveDiffSelector(ctx, relPath, headSel, readable)
	if err != nil {
		return unresolvedDiff(relPath, err)
	}
	comp, err := b.cfg.History.Comparison.CompareVersionPair(ctx, b.cfg.ProjectID, baseVID, headVID)
	if err != nil {
		return unresolvedDiff(relPath, err)
	}
	before, after := sideOf(comp.Before), sideOf(comp.After)
	here := ledgerLocation{b.cfg.Root.ID, relPath}
	var gaps []recordrelations.Incomplete
	if diffSelectorOf(baseSel) == VersionSelectorHead {
		gaps, err = b.standNow(compare, ctx, here, &before, &after)
	} else if diffSelectorOf(headSel) == VersionSelectorHead {
		gaps, err = b.standNow(compare, ctx, here, &after, &before)
	}
	if err != nil {
		return nil, nil, err
	}
	for _, side := range []diffSide{before, after} {
		// A file moved this session has its old path on one side.
		if side.at.rootID != "" && side.at.rootID != b.cfg.Root.ID || side.at.rel != "" && !readable(side.at.rel) {
			return nil, []recordrelations.Incomplete{b.withheld()}, nil
		}
		if !side.comparable {
			return nil, []recordrelations.Incomplete{{Reason: recordrelations.ReasonLedgerUnavailable, Subject: relPath, Count: 1}}, nil
		}
	}
	rows, more, err := b.deliverDiff(ctx, req, relPath, before, after)
	return rows, append(gaps, more...), err
}

// diffSide is one text of a comparison and the place it was written at. Without
// a version nothing is known of who wrote its lines.
type diffSide struct {
	at         ledgerLocation
	versionID  string
	text       string
	comparable bool
}

func sideOf(side sourceledger.ComparisonSide) diffSide {
	return diffSide{at: ledgerLocation{side.RootID, side.Path}, versionID: side.VersionID, text: side.Content, comparable: hasComparableText(side)}
}

// standNow makes side the file as it is now. A program or a person can have
// changed it after its last recorded version, for which other holds the text it is
// compared with. A file that cannot be looked at keeps its recorded version, and
// the gap says so.
func (b *rootBinder) standNow(compare, ctx context.Context, at ledgerLocation, side, other *diffSide) ([]recordrelations.Incomplete, error) {
	live, err := b.liveFile(compare, at)
	if err != nil {
		return treeGap(ctx, err, at.rel)
	}
	recorded, decoded := workspacebaseline.ComparableText(side.text)
	if live.Present && live.HasText && side.comparable && decoded && recorded == live.Text || !live.Present && side.text == "" && side.comparable {
		return nil, nil
	}
	*side = diffSide{at: at, text: live.Text, comparable: live.HasText || !live.Present}
	if other.comparable {
		other.text, other.comparable = workspacebaseline.ComparableText(other.text)
	}
	return nil, nil
}

// deliverDiff returns the changed lines and names the files that they are from,
// each at its own place: a file may have moved from a credential name.
func (b *rootBinder) deliverDiff(ctx context.Context, req recordrelations.Request, relPath string, before, after diffSide) ([]recordrelations.SourceDiffRow, []recordrelations.Incomplete, error) {
	var actors func(line int) string
	if after.versionID != "" {
		var err error
		if actors, err = b.lineActors(ctx, after.versionID); err != nil {
			return nil, nil, err
		}
	}
	for _, side := range []diffSide{before, after} {
		req.ShowsFileText(recordrelations.FileText{RootID: side.at.rootID, Path: side.at.rel, Text: side.text})
	}
	return diffRowsOf(relPath, before.text, after.text, actors)
}

// unresolvedDiff answers a read whose version could not be read.
func unresolvedDiff(relPath string, err error) ([]recordrelations.SourceDiffRow, []recordrelations.Incomplete, error) {
	if !isHistoryMissing(err) {
		return nil, nil, fmt.Errorf("source_diff versions: %w", err)
	}
	return nil, []recordrelations.Incomplete{unrecorded(relPath)}, nil
}

// diffSelectorOf is the state a selector names, or empty for a version id.
func diffSelectorOf(sel string) string {
	switch sel {
	case "", "current", VersionSelectorHead:
		return VersionSelectorHead
	case VersionSelectorBaseline:
		return VersionSelectorBaseline
	}
	return ""
}

// hasComparableText is false for a side whose bytes are binary or not kept,
// which would otherwise compare as an empty file.
func hasComparableText(side sourceledger.ComparisonSide) bool {
	switch side.Availability {
	case api.SourceContentAvailabilityAvailable, api.SourceContentAvailabilityAbsent, api.SourceContentAvailabilityDirectory:
		return true
	case api.SourceContentAvailabilityUnavailable, api.SourceContentAvailabilityNotCaptured,
		api.SourceContentAvailabilityBinary, api.SourceContentAvailabilityUnresolved:
	}
	return false
}

// resolveDiffSelector names the version one side of a diff compares. It is
// empty for a side on which the file did not exist.
func (b *rootBinder) resolveDiffSelector(ctx context.Context, relPath, sel string, readable func(string) bool) (string, error) {
	switch diffSelectorOf(sel) {
	case VersionSelectorHead:
		current, err := resolveRecordedFile(ctx, b.cfg.History.Files, b.cfg.ProjectID, b.cfg.Branch, b.cfg.Root.ID, relPath)
		return current.versionID, err
	case VersionSelectorBaseline:
		floor, known, err := b.sessionFloor(ctx)
		if err != nil {
			return "", err
		}
		if !known {
			return "", sourceledger.ErrHistoryNotFound
		}
		return sessionBaselineVersion(ctx, b.cfg.History.Files, b.cfg.ProjectID, b.cfg.Branch, b.cfg.Root.ID, relPath, floor)
	}
	version, err := b.cfg.History.Files.ReadRestorableVersion(ctx, b.cfg.ProjectID, sel)
	if errors.Is(err, sourceledger.ErrVersionUnavailable) {
		// Only a version of this path may be told to exist.
		visible, visErr := b.versionVisible(ctx, relPath, sel)
		if visErr != nil {
			return "", visErr
		}
		if !visible {
			err = sourceledger.ErrHistoryNotFound
		}
	}
	if isHistoryMissing(err) {
		return "", versionError(relPath, sel, err)
	}
	if err != nil {
		return "", err
	}
	ofPath, err := b.versionOfPath(ctx, relPath, version, readable)
	if err != nil {
		return "", err
	}
	if !ofPath {
		return "", versionError(relPath, sel, sourceledger.ErrHistoryNotFound)
	}
	return sel, nil
}

// versionOfPath reports whether a version belongs to the file at relPath,
// also under the path it had before a move.
func (b *rootBinder) versionOfPath(ctx context.Context, relPath string, version sourceledger.RestorableVersion, readable func(string) bool) (bool, error) {
	if version.RootID != b.cfg.Root.ID || !readable(version.Path) {
		return false, nil
	}
	if version.Path != relPath {
		current, err := resolveRecordedFile(ctx, b.cfg.History.Files, b.cfg.ProjectID, b.cfg.Branch, b.cfg.Root.ID, relPath)
		if isHistoryMissing(err) || err == nil && current.fileID != version.FileID {
			return false, nil
		}
		if err != nil {
			return false, err
		}
	}
	return b.versionVisible(ctx, version.Path, version.ID)
}

func (b *rootBinder) versionVisible(ctx context.Context, relPath, versionID string) (bool, error) {
	return b.cfg.History.Files.IsVersionVisibleOnBranch(ctx, b.cfg.ProjectID, b.cfg.Branch, b.cfg.Root.ID, relPath, versionID,
		b.cfg.WorkerTree.BaselinePath, b.cfg.WorkerTree.BranchRoot, b.cfg.AllRoots)
}

// lineActors names who wrote each line of a version. It is nil when the
// version's authors are not recorded.
func (b *rootBinder) lineActors(ctx context.Context, versionID string) (func(line int) string, error) {
	res, known, err := b.cfg.History.Files.VersionAttribution(ctx, b.cfg.ProjectID, versionID)
	if err != nil {
		return nil, fmt.Errorf("source_diff attribution: %w", err)
	}
	if !known {
		return nil, nil
	}
	actors := map[int]string{}
	for _, iv := range res.Intervals {
		actor := string(sourceledger.ClassifyActor(iv.Origin, iv.SessionID, b.cfg.SessionID))
		for line := iv.StartLine; line <= iv.EndLine; line++ {
			if prev, exists := actors[line]; exists && prev != actor {
				actors[line] = string(sourceledger.ActorMixed)
			} else {
				actors[line] = actor
			}
		}
	}
	return func(line int) string {
		if actor := actors[line]; actor != "" {
			return actor
		}
		return string(sourceledger.ActorUnknown)
	}, nil
}

// diffRowsOf compares two texts line by line and numbers each run of changed
// lines as one hunk. Only an added line has an author: a removed one is not in
// the compared version.
func diffRowsOf(relPath, before, after string, actors func(line int) string) ([]recordrelations.SourceDiffRow, []recordrelations.Incomplete, error) {
	oldLines, newLines := diffLines(before), diffLines(after)
	script, err := linediff.Script(oldLines, newLines, nil, linediff.MaxCells)
	if errors.Is(err, linediff.ErrTooLarge) {
		return nil, []recordrelations.Incomplete{{Reason: recordrelations.ReasonBudget, Subject: relPath, Count: 1}}, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("source_diff lines: %w", err)
	}
	var rows []recordrelations.SourceDiffRow
	hunk, inHunk := int64(0), false
	for _, op := range script {
		if op.Tag == ' ' {
			inHunk = false
			continue
		}
		if !inHunk {
			hunk++
			inHunk = true
		}
		row := recordrelations.SourceDiffRow{Hunk: hunk, Op: string(op.Tag)}
		if op.Tag == '-' {
			row.OldLine, row.Text = lineNumber(op.Old), strings.TrimSuffix(oldLines[op.Old], "\n")
		} else {
			row.NewLine, row.Text = lineNumber(op.New), strings.TrimSuffix(newLines[op.New], "\n")
			if actors != nil {
				row.Actor = optString(actors(op.New + 1))
			}
		}
		rows = append(rows, row)
	}
	return rows, nil, nil
}

func lineNumber(index int) *int64 {
	line := int64(index) + 1
	return &line
}

// diffLines keeps each line's newline, so a last line that only gained or lost
// its newline is a changed line.
func diffLines(text string) []string {
	lines := strings.SplitAfter(text, "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}
