package sourcerelations

import (
	"context"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/pkg/api"
)

func (b *rootBinder) readSourceDiff(ctx context.Context, req recordrelations.Request) ([]recordrelations.SourceDiffRow, []recordrelations.Incomplete, error) {
	before := b.settle(ctx)
	rows, gaps, err := b.diffRows(ctx, req)
	if err != nil {
		return nil, nil, err
	}
	_, open := b.windowGaps(before)
	return rows, append(gaps, open...), nil
}

func (b *rootBinder) diffRows(ctx context.Context, req recordrelations.Request) ([]recordrelations.SourceDiffRow, []recordrelations.Incomplete, error) {
	relPath, _ := req.Equal["path"].(string)
	baseSel, _ := req.Equal["base_version_id"].(string)
	headSel, _ := req.Equal["head_version_id"].(string)
	relPath = strings.TrimSpace(relPath)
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
		return nil, nil, nil
	}
	if b.cfg.History.Comparison == nil {
		return nil, []recordrelations.Incomplete{{Reason: recordrelations.ReasonLedgerUnavailable, Subject: relPath, Count: 1}}, nil
	}

	baseVID, err := b.resolveDiffSelector(ctx, relPath, baseSel)
	if err != nil {
		if isHistoryMissing(err) {
			return b.workerTreeDiffRows(ctx, relPath)
		}
		return nil, nil, err
	}
	headVID, err := b.resolveDiffSelector(ctx, relPath, headSel)
	if err != nil {
		if isHistoryMissing(err) {
			return b.workerTreeDiffRows(ctx, relPath)
		}
		return nil, nil, err
	}

	comp, err := b.cfg.History.Comparison.CompareVersionPair(ctx, b.cfg.ProjectID, baseVID, headVID)
	if err != nil {
		if isHistoryMissing(err) {
			return b.workerTreeDiffRows(ctx, relPath)
		}
		return nil, nil, fmt.Errorf("source_diff compare: %w", err)
	}
	if comp.After.RootID != "" && comp.After.RootID != b.cfg.Root.ID {
		return nil, nil, nil
	}
	if comp.Before.RootID != "" && comp.Before.RootID != b.cfg.Root.ID {
		return nil, nil, nil
	}
	// The baseline of a file moved this session has the file's old path.
	if (comp.After.Path != "" && comp.After.Path != relPath) || (comp.Before.Path != "" && !readable(comp.Before.Path)) {
		return nil, nil, nil
	}
	if !hasComparableText(comp.Before) || !hasComparableText(comp.After) {
		return nil, []recordrelations.Incomplete{{Reason: recordrelations.ReasonLedgerUnavailable, Subject: relPath, Count: 1}}, nil
	}

	lineActors, err := b.lineActorMap(ctx, relPath)
	if err != nil {
		return nil, nil, err
	}
	return buildAttributedDiffRows(comp.Before.Content, comp.After.Content, lineActors), nil, nil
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
func (b *rootBinder) resolveDiffSelector(ctx context.Context, relPath, sel string) (string, error) {
	switch sel {
	case "", VersionSelectorHead, "current":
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
	default:
		ver, err := b.cfg.History.Files.ReadRestorableVersion(ctx, b.cfg.ProjectID, sel)
		if err != nil {
			return "", err
		}
		visible, err := checkBranchLineage(ctx, b.cfg.History.Files, b.cfg.ProjectID, b.cfg.Branch, b.cfg.Root.ID, relPath, ver,
			b.cfg.WorkerTree.BaselinePath, b.cfg.WorkerTree.BranchRoot, b.cfg.AllRoots)
		if err != nil {
			return "", err
		}
		if !visible {
			return "", sourceledger.ErrHistoryNotFound
		}
		return sel, nil
	}
}

func (b *rootBinder) lineActorMap(ctx context.Context, relPath string) (map[int]string, error) {
	res, err := b.cfg.History.Files.QueryAttribution(ctx, b.cfg.ProjectID, b.cfg.Branch, b.cfg.Root.ID, relPath)
	if isHistoryMissing(err) || err == nil && res.FileID == "" {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("source_diff attribution: %w", err)
	}
	out := make(map[int]string, len(res.Intervals)*4)
	for _, iv := range res.Intervals {
		actor := string(sourceledger.ClassifyActor(iv.Origin, iv.SessionID, b.cfg.SessionID))
		for ln := iv.StartLine; ln <= iv.EndLine; ln++ {
			out[ln] = actor
		}
	}
	return out, nil
}

func (b *rootBinder) workerTreeDiffRows(ctx context.Context, relPath string) ([]recordrelations.SourceDiffRow, []recordrelations.Incomplete, error) {
	if b.cfg.WorkspaceKind != api.SourceWorkspaceKindWorker || b.cfg.History.Tree == nil {
		return nil, []recordrelations.Incomplete{unrecorded(relPath)}, nil
	}
	budget := b.cfg.TreeBudget
	if budget == 0 {
		budget = sourceledger.WindowSettleBudget
	}
	tctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	key := projectroot.DisplayPath(b.cfg.AllRoots, "", b.cfg.Root.ID, relPath)
	cmp, err := b.cfg.History.Tree.TreePathChange(tctx, b.cfg.WorkerTree, key)
	if err != nil {
		gaps, err := treeGap(ctx, err, relPath)
		return nil, gaps, err
	}
	if cmp.Absent || (cmp.HasBefore && cmp.HasAfter && cmp.Before == cmp.After) {
		return nil, nil, nil
	}
	return buildAttributedDiffRows(cmp.Before, cmp.After, nil), nil, nil
}

// buildAttributedDiffRows computes a line-level Myers/LCS diff grouped into
// contiguous hunks with per-line actor attribution.
func buildAttributedDiffRows(before, after string, lineActors map[int]string) []recordrelations.SourceDiffRow {
	oldLines := splitDiffLines(before)
	newLines := splitDiffLines(after)
	ops := diffLineOps(oldLines, newLines)

	var rows []recordrelations.SourceDiffRow
	hunk := int64(0)
	inHunk := false
	for _, op := range ops {
		if op.kind == " " {
			inHunk = false
			continue
		}
		if !inHunk {
			hunk++
			inHunk = true
		}
		var oldLine, newLine *int64
		var actor *string
		if op.oldLine > 0 {
			v := int64(op.oldLine)
			oldLine = &v
		}
		if op.newLine > 0 {
			v := int64(op.newLine)
			newLine = &v
			if a := lineActors[op.newLine]; a != "" {
				actor = &a
			} else {
				u := string(sourceledger.ActorUnknown)
				actor = &u
			}
		} else {
			u := string(sourceledger.ActorUnknown)
			actor = &u
		}
		rows = append(rows, recordrelations.SourceDiffRow{
			Hunk:    hunk,
			OldLine: oldLine,
			NewLine: newLine,
			Op:      op.kind,
			Actor:   actor,
			Text:    op.text,
		})
	}
	return rows
}

type diffOp struct {
	kind    string
	oldLine int
	newLine int
	text    string
}

func splitDiffLines(s string) []string {
	if s == "" {
		return nil
	}
	lines := strings.Split(s, "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}

func diffLineOps(a, b []string) []diffOp {
	n, m := len(a), len(b)
	// Bound DP table size; fall back to delete-all + insert-all for huge files.
	if int64(n)*int64(m) > 4<<20 {
		out := make([]diffOp, 0, n+m)
		for i, line := range a {
			out = append(out, diffOp{kind: "-", oldLine: i + 1, text: line})
		}
		for j, line := range b {
			out = append(out, diffOp{kind: "+", newLine: j + 1, text: line})
		}
		return out
	}
	dp := make([][]int, n+1)
	for i := range dp {
		dp[i] = make([]int, m+1)
	}
	for i := n - 1; i >= 0; i-- {
		for j := m - 1; j >= 0; j-- {
			if a[i] == b[j] {
				dp[i][j] = dp[i+1][j+1] + 1
			} else if dp[i+1][j] >= dp[i][j+1] {
				dp[i][j] = dp[i+1][j]
			} else {
				dp[i][j] = dp[i][j+1]
			}
		}
	}
	var out []diffOp
	i, j := 0, 0
	for i < n && j < m {
		if a[i] == b[j] {
			out = append(out, diffOp{kind: " ", oldLine: i + 1, newLine: j + 1, text: a[i]})
			i++
			j++
		} else if dp[i+1][j] >= dp[i][j+1] {
			out = append(out, diffOp{kind: "-", oldLine: i + 1, text: a[i]})
			i++
		} else {
			out = append(out, diffOp{kind: "+", newLine: j + 1, text: b[j]})
			j++
		}
	}
	for ; i < n; i++ {
		out = append(out, diffOp{kind: "-", oldLine: i + 1, text: a[i]})
	}
	for ; j < m; j++ {
		out = append(out, diffOp{kind: "+", newLine: j + 1, text: b[j]})
	}
	return out
}
