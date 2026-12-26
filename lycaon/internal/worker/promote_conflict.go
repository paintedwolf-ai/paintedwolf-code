package worker

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"

	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/oswalk"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/pkg/api"
)

// promoteConflictMaxFileBytes bounds the text that a conflict compares and
// shows. A larger file still lands.
const promoteConflictMaxFileBytes = 2 << 20 // 2 MiB

// exceedsPromoteTextLimit is the single check for whether a file is too large
// for text comparison, display, or text-based resolution.
func exceedsPromoteTextLimit(size int64) bool {
	return size > promoteConflictMaxFileBytes
}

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
	// comparable means Primary and Branch are the content of files that were
	// read, and Base is that of the file they started from, or there was none.
	// Only such a conflict may be merged by itself: an empty string also stands
	// for a deleted file, a link and a version that was too large or not readable.
	comparable bool
	// baseUnknown means Base is empty because no base is known.
	baseUnknown bool
}

// baseDelta is what the worker changed since the base, or nothing when no base
// is known: against an empty one the whole file would look added.
func (c PromoteConflict) baseDelta() string {
	if c.baseUnknown {
		return ""
	}
	return BranchDelta(c.Base, c.Branch)
}

// promoteReasonUnreadable marks a path whose versions could not all be read.
const promoteReasonUnreadable = "unreadable merge inputs"

// PromoteMergeResult is a clean 3-way merge product for one path.
// When SourcePath is set, the file is streamed directly from disk instead of held in Content.
type PromoteMergeResult struct {
	Path         string
	Content      string
	Encoding     string
	SourcePath   string
	SourceSHA256 string
	SourceSize   int64
}

type promotePrimarySnapshot struct {
	content []byte
	sha256  string
	size    int64
	exists  bool
	mode    os.FileMode
	// unread means the file could not be read, so the other fields say nothing.
	unread bool
}

// PromoteAssessment classifies every path as clean or conflicting.
type PromoteAssessment struct {
	Conflicts         []PromoteConflict `json:"conflicts,omitempty"`
	CleanPaths        []string          `json:"clean_paths,omitempty"`
	DeletedPaths      []string          `json:"deleted_paths,omitempty"`
	MergeResults      []PromoteMergeResult
	OverlapJobIDs     []string           `json:"overlap_job_ids,omitempty"`
	PathOrders        []PromotePathOrder `json:"-"`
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
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if info.IsDir() {
		return nil, os.ErrNotExist
	}
	return os.ReadFile(path)
}

func fillMergeResult(out *api.WorkerMergeResult, assessment PromoteAssessment, opts promoteOutputOpts) {
	if out == nil {
		return
	}
	out.CleanPaths = append([]string(nil), assessment.CleanPaths...)
	for _, c := range assessment.Conflicts {
		out.Conflicts = append(out.Conflicts, projectConflictForOutput(c, opts.Detail))
	}
	out.PathStatus = buildPathStatus(assessment, out.Applied, opts.Dropped)
	out.ReadyResolutions = buildReadyResolutions(assessment)
	out.OverlapJobIDs = allOverlapJobIDs(assessment)
	if len(assessment.Conflicts) > 0 {
		out.ConflictDigest = buildConflictDigest(assessment.Conflicts)
	}
	order, promoteAfter, blockedBy, _ := aggregateOverlayPromoteOrder(assessment.PathOrders)
	if order != api.WorkerPromoteOrderIndependent || len(promoteAfter) > 0 || len(blockedBy) > 0 {
		out.PromoteOrder = order
		out.PromoteAfter = promoteAfter
		out.BlockedBy = blockedBy
	}
}

func buildConflictDigest(conflicts []PromoteConflict) []api.WorkerPromoteConflictDigest {
	if len(conflicts) == 0 {
		return nil
	}
	out := make([]api.WorkerPromoteConflictDigest, 0, len(conflicts))
	for _, c := range conflicts {
		tier := ClassifyConflictTier(c)
		branchDelta := BranchDelta(c.Primary, c.Branch)
		out = append(out, tooloutput.BuildConflictDigestRow(
			c.Path,
			digestSummaryForConflict(c, tier),
			c.Hunks,
			shortenDeltaForInline(branchDelta),
			shortenDeltaForInline(c.baseDelta()),
			tier,
		))
	}
	return out
}
