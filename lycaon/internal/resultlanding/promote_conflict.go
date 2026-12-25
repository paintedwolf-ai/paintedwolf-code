package resultlanding

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"syscall"

	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/oswalk"
	"github.com/lycaon/lycaon/internal/overlayplan"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/runeclamp"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/pkg/api"
)

// promoteConflictMaxFileBytes bounds the text that a conflict compares and
// shows. A larger file still lands.
const promoteConflictMaxFileBytes = 2 << 20 // 2 MiB

// PromoteConflict explains why a path needs coordinator reconcile.
type PromoteConflict struct {
	Path          string `json:"path"`
	Reason        string `json:"reason"`
	Base          string `json:"base,omitempty"`
	Primary       string `json:"primary,omitempty"`
	Branch        string `json:"branch,omitempty"`
	Hunks         []api.WorkerMergeHunk
	OverlapJobIDs []string `json:"overlap_job_ids,omitempty"`
	Summary       []string `json:"summary,omitempty"`
	// A side is known when it was read as a file, or as there being none. The
	// empty text of any other side stands for no version at all.
	baseKnown, projectKnown, workerKnown bool
	// notFiles means the project or the worker has a link, a folder or an unread
	// file there, so that neither version can take the other's place.
	notFiles bool
	// notes say what the text alone does not, ahead of what differs.
	notes []string
}

// baseDelta is what the worker changed since the base, and branchDelta what it
// has that the project does not. Against a side that is not known, the whole
// file would look added.
func (c PromoteConflict) baseDelta() string { return knownDelta(c.baseKnown, c.Base, c) }

func (c PromoteConflict) branchDelta() string { return knownDelta(c.projectKnown, c.Primary, c) }

func knownDelta(known bool, from string, c PromoteConflict) string {
	if !known || !c.workerKnown {
		return ""
	}
	return BranchDelta(from, c.Branch)
}

// PromoteMergeResult is what the project's file holds once the result has landed.
type PromoteMergeResult struct {
	Path string
	Body []byte
}

type promotePrimarySnapshot struct {
	content []byte
	exists  bool
	mode    os.FileMode
	// unread means the file could not be read, so the other fields say nothing.
	unread bool
}

// PromoteAssessment classifies every path as clean or conflicting.
type PromoteAssessment struct {
	Conflicts    []PromoteConflict `json:"conflicts,omitempty"`
	CleanPaths   []string          `json:"clean_paths,omitempty"`
	DeletedPaths []string          `json:"deleted_paths,omitempty"`
	MergeResults []PromoteMergeResult
	// PathOrders and Order are how it lands among the other open results, once asked.
	PathOrders        []overlayplan.FileOrder `json:"-"`
	Order             ResultOrder             `json:"-"`
	checkpointID      string
	checkpointPreview *checkpoint.PromotionPreview
	primary           map[string]promotePrimarySnapshot
}

func expandOverlayPromoteFiles(promote PromoteRoots, roots []string) ([]string, error) {
	if len(promote.Roots) <= 1 {
		return expandOverlayPromoteFilesFlat(promote, roots)
	}
	return expandOverlayPromoteFilesMultiRoot(promote, roots)
}

func expandOverlayPromoteFilesFlat(promote PromoteRoots, roots []string) ([]string, error) {
	seen := map[string]struct{}{}
	var files []string
	add := func(rel string) {
		rel = filepath.ToSlash(filepath.Clean(strings.TrimSpace(rel)))
		rel = projectroot.BaselineDisplayPath(promote.Roots, promote.singleRootID(), rel)
		if rel == "" || rel == "." || sandbox.HasParentTraversal(rel) {
			return
		}
		if _, ok := seen[rel]; ok {
			return
		}
		seen[rel] = struct{}{}
		files = append(files, rel)
	}
	for _, raw := range roots {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		abs := filepath.Join(promote.BranchRoot, filepath.FromSlash(raw))
		info, err := os.Stat(abs)
		if err != nil {
			if os.IsNotExist(err) || errors.Is(err, syscall.ENOTDIR) {
				continue
			}
			return nil, err
		}
		if !info.IsDir() {
			add(raw)
			continue
		}
		err = filepath.WalkDir(abs, func(walked string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return oswalk.Skip(walkErr)
			}
			if d.IsDir() {
				return nil
			}
			rel, relErr := filepath.Rel(promote.BranchRoot, walked)
			if relErr != nil {
				return oswalk.Skip(relErr)
			}
			add(filepath.ToSlash(rel))
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	sort.Strings(files)
	return files, nil
}

func expandOverlayPromoteFilesMultiRoot(promote PromoteRoots, roots []string) ([]string, error) {
	seen := map[string]struct{}{}
	var files []string
	add := func(qualified string) {
		qualified = filepath.ToSlash(strings.TrimSpace(qualified))
		if qualified == "" || qualified == "." || sandbox.HasParentTraversal(qualified) {
			return
		}
		if _, ok := seen[qualified]; ok {
			return
		}
		seen[qualified] = struct{}{}
		files = append(files, qualified)
	}
	for _, raw := range roots {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		// Requested paths are baseline spellings: bare rel paths are
		// primary-relative and "@label/rel" addresses another attached root.
		// Resolve each to its structured identity, then stat the branch
		// location that identity maps to.
		root, scopeRel, ok := projectroot.ParseBaselinePath(promote.Roots, raw)
		if !ok || scopeRel == "" || scopeRel == "." {
			continue
		}
		branchAbs, err := branchAbsFor(promote, root.ID, scopeRel)
		if err != nil {
			continue
		}
		info, err := os.Stat(branchAbs)
		if err != nil {
			if os.IsNotExist(err) || errors.Is(err, syscall.ENOTDIR) {
				continue
			}
			return nil, err
		}
		if !info.IsDir() {
			add(projectroot.BaselineDisplayPath(promote.Roots, root.ID, scopeRel))
			continue
		}
		err = filepath.WalkDir(branchAbs, func(walked string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return oswalk.Skip(walkErr)
			}
			if d.IsDir() {
				return nil
			}
			rel, relErr := filepath.Rel(branchAbs, walked)
			if relErr != nil {
				return oswalk.Skip(relErr)
			}
			add(projectroot.BaselineDisplayPath(promote.Roots, root.ID, scopeRel+"/"+filepath.ToSlash(rel)))
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	sort.Strings(files)
	return files, nil
}

func readPromoteFile(path string) ([]byte, error) {
	body, exists, _, err := readOptionalPromoteFile(path)
	if err == nil && !exists {
		err = os.ErrNotExist
	}
	return body, err
}

func fillMergeResult(ctx context.Context, out *api.WorkerMergeResult, assessment PromoteAssessment, opts promoteOutputOpts) error {
	if out == nil {
		return nil
	}
	out.CleanPaths = append([]string(nil), assessment.CleanPaths...)
	for _, c := range assessment.Conflicts {
		out.Conflicts = append(out.Conflicts, projectConflictForOutput(c, opts.Detail))
	}
	var err error
	if out.PathStatus, err = buildPathStatus(ctx, assessment, out.Applied, opts.Dropped); err != nil {
		return err
	}
	out.ReadyResolutions = buildReadyResolutions(assessment)
	out.OverlapJobIDs = allOverlapJobIDs(assessment)
	if len(assessment.Conflicts) > 0 {
		out.ConflictDigest = buildConflictDigest(assessment.Conflicts)
	}
	if order := assessment.Order; order.Kind != "" && order.Kind != api.WorkerPromoteOrderIndependent {
		out.PromoteOrder, out.PromoteAfter, out.BlockedBy = order.Kind, order.After, order.Before
	}
	return nil
}

func buildConflictDigest(conflicts []PromoteConflict) []api.WorkerPromoteConflictDigest {
	if len(conflicts) == 0 {
		return nil
	}
	out := make([]api.WorkerPromoteConflictDigest, 0, len(conflicts))
	for _, c := range conflicts {
		tier := ClassifyConflictTier(c)
		out = append(out, tooloutput.BuildConflictDigestRow(
			c.Path,
			buildConflictSummary(c),
			c.Hunks,
			shortenDeltaForInline(c.branchDelta()),
			shortenDeltaForInline(c.baseDelta()),
			tier,
		))
	}
	return out
}

const promoteBranchDeltaMaxBytes = 4096

// BranchDelta lists the lines that differ from primary to branch, as merging sees them.
func BranchDelta(primary, branch string) string {
	var out strings.Builder
	write := func(sign string, lines []string) bool {
		for _, line := range lines {
			if out.Len() >= promoteBranchDeltaMaxBytes {
				return false
			}
			out.WriteString(sign + strings.TrimRight(line, "\r\n") + "\n")
		}
		return true
	}
	for _, change := range checkpoint.LineChanges(primary, branch) {
		if !write("- ", change.Removed) || !write("+ ", change.Added) {
			return strings.TrimSpace(out.String()) + "\n…"
		}
	}
	return strings.TrimSpace(out.String())
}

func buildConflictSummary(c PromoteConflict) []string {
	out := slices.Clone(c.notes)
	maxLines := tooloutput.MaxInlineConflictSummaryLines
	for i, h := range c.Hunks {
		if i >= maxLines {
			out = append(out, "…")
			break
		}
		if line := formatHunkSummaryLine(h); line != "" {
			out = append(out, line)
		}
	}
	if len(out) == 0 {
		if delta := strings.TrimSpace(c.branchDelta()); delta != "" {
			for i, line := range strings.Split(delta, "\n") {
				if i >= maxLines-1 {
					out = append(out, "…")
					break
				}
				line = strings.TrimSpace(line)
				if line != "" {
					out = append(out, line)
				}
			}
		}
	}
	return out
}

func formatHunkSummaryLine(h api.WorkerMergeHunk) string {
	end := h.EndLine
	if end <= 0 {
		end = h.StartLine
	}
	rangeLabel := fmt.Sprintf("L%d", h.StartLine)
	if end > h.StartLine {
		rangeLabel = fmt.Sprintf("L%d-%d", h.StartLine, end)
	}
	var parts []string
	if line := strings.TrimSpace(h.Primary); line != "" {
		parts = append(parts, "primary: "+truncateConflictLine(line))
	}
	if line := strings.TrimSpace(h.Branch); line != "" {
		parts = append(parts, "branch: "+truncateConflictLine(line))
	}
	if len(parts) == 0 {
		return rangeLabel
	}
	return rangeLabel + ": " + strings.Join(parts, " | ")
}

func truncateConflictLine(s string) string {
	const maxBytes = 120
	return runeclamp.ClampBytes(strings.TrimSpace(s), maxBytes)
}
