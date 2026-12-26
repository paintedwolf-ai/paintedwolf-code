package workspace

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/workerplacement"
)

// BuildLocalDataInventory aggregates workspace job trees and coordinator recovery records into the
// three local-data buckets: BucketRetainedWorkerResults, BucketInterruptedWorkingData, and
// BucketDisposableRuntimeCache.
func BuildLocalDataInventory(
	ctx context.Context,
	branchRoot string,
	coord *recovery.Coordinator,
) (recovery.LocalDataInventory, error) {
	inv := recovery.LocalDataInventory{
		FormatVersion: recovery.FormatVersion,
		UpdatedAt:     time.Now().UTC(),
	}
	if coord != nil {
		loaded, err := coord.LoadInventory()
		if err != nil {
			return recovery.LocalDataInventory{}, err
		}
		inv.Entries = append(inv.Entries, loaded.Entries...)
	}
	trees, err := ListJobTrees(ctx, branchRoot)
	if err != nil {
		return recovery.LocalDataInventory{}, err
	}
	for _, t := range trees {
		if t.Presence != TreePresent {
			continue
		}
		inv.Entries = append(inv.Entries, recovery.InventoryEntry{
			ID:        "branch-" + t.ProjectKey + "-" + t.JobID,
			Bucket:    classifyBranchTree(coord, t.JobID),
			WorkerID:  t.JobID,
			Path:      t.Root,
			Bytes:     t.AllocatedBytes,
			UpdatedAt: t.LastUsed,
		})
	}
	return inv, nil
}

// TreePresence distinguishes a missing disk from a mount that does not
// answer stat. Its journal and layout can still be read in the latter case.
type TreePresence uint8

const (
	TreeAbsent TreePresence = iota
	TreePresent
	TreeUnanswered
	VolumeUnavailable
)

// JobTree is one worker branch under the engine's branch root, present on
// disk or evicted down to its .meta record.
type JobTree struct {
	ProjectKey string
	JobID      string
	Root       string
	Presence   TreePresence
	// AllocatedBytes is the allocated on-disk size of a present tree, not its
	// logical size.
	AllocatedBytes int64
	LastUsed       time.Time
	Roots          []projectroot.RootRef
}

// classifyBranchTree separates a tree a retained checkpoint can rebuild from one that may hold
// the only copy of its work, including when its recovery record cannot be read.
func classifyBranchTree(coord *recovery.Coordinator, jobID string) recovery.InventoryBucket {
	if coord == nil {
		return recovery.BucketInterruptedWorkingData
	}
	journal, err := coord.LoadWorkerJournal(jobID)
	if err == nil && journal.LastPublishedCheckpointID != "" && journal.ActivePhase == "" {
		return recovery.BucketDisposableRuntimeCache
	}
	return recovery.BucketInterruptedWorkingData
}

// ListJobTrees inventories every branch under branchRoot and the registered
// placement folders, across projects.
func ListJobTrees(ctx context.Context, branchRoot string) ([]JobTree, error) {
	branchRoot = strings.TrimSpace(branchRoot)
	if branchRoot == "" {
		return nil, nil
	}
	stateRoot := filepath.Dir(branchRoot)
	volumes, err := workerplacement.OpenVolumes(stateRoot)
	if err != nil {
		return nil, err
	}
	defer volumes.Close()
	byBranch := map[string]JobTree{}
	for _, branch := range volumes.PlacedBranches() {
		if !branch.Available && validBranchName(branch.JobID) {
			mergeJobTree(byBranch, JobTree{ProjectKey: branch.ProjectKey, JobID: branch.JobID, Root: branch.Root, Presence: VolumeUnavailable}, false)
		}
	}
	err = visitBranchBases(volumes, branchRoot, func(base branchBase) error {
		trees, err := listJobTreesUnder(ctx, base)
		if err != nil {
			return err
		}
		for _, tree := range trees {
			mergeJobTree(byBranch, tree, base.id == "")
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	out := make([]JobTree, 0, len(byBranch))
	for _, tree := range byBranch {
		out = append(out, tree)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].ProjectKey != out[j].ProjectKey {
			return out[i].ProjectKey < out[j].ProjectKey
		}
		return out[i].JobID < out[j].JobID
	})
	return out, nil
}

// mergeJobTree keeps one row per job. A state-folder tree wins, as it does when
// resolving; otherwise the placed record replaces its state-folder layout record.
func mergeJobTree(byBranch map[string]JobTree, tree JobTree, inState bool) {
	key := workerplacement.BranchKey(tree.ProjectKey, tree.JobID)
	if existing, ok := byBranch[key]; ok && existing.Presence == TreePresent && !inState {
		return
	}
	if _, ok := byBranch[key]; ok && inState && tree.Presence != TreePresent {
		return
	}
	byBranch[key] = tree
}

func listJobTreesUnder(ctx context.Context, base branchBase) ([]JobTree, error) {
	projects, err := fs.ReadDir(base.root.FS(), ".")
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []JobTree
	for _, project := range projects {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !project.IsDir() || !validProjectKey(project.Name()) {
			continue
		}
		trees, err := listProjectJobTrees(ctx, base, project.Name())
		if err != nil {
			return nil, err
		}
		out = append(out, trees...)
	}
	return out, nil
}

func listProjectJobTrees(ctx context.Context, base branchBase, projectKey string) ([]JobTree, error) {
	project, err := workerplacement.OpenDirectory(base.root, projectKey)
	if err != nil {
		return nil, err
	}
	defer func() { _ = project.Close() }()
	parent := filepath.Clean(project.Name())
	entries, err := projectDirectories(project)
	if err != nil {
		return nil, err
	}
	byJob := map[string]*JobTree{}
	tree := func(jobID string) *JobTree {
		t, ok := byJob[jobID]
		if !ok {
			t = &JobTree{ProjectKey: projectKey, JobID: jobID, Root: filepath.Join(parent, jobID)}
			byJob[jobID] = t
		}
		return t
	}
	for _, entry := range entries {
		name := entry.name
		if enginepaths.IsJobMetaDirName(name) {
			if jobID := strings.TrimSuffix(name, enginepaths.JobMetaDirSuffix); jobID != "" {
				tree(jobID)
			}
			continue
		}
		job := tree(name)
		job.Presence = TreePresent
		if entry.unavailable {
			job.Presence = TreeUnanswered
		}
	}
	out := make([]JobTree, 0, len(byJob))
	for _, t := range byJob {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if owner := base.owners[workerplacement.BranchKey(projectKey, t.JobID)]; owner != "" && owner != base.id {
			continue
		}
		err := inspectJobTree(ctx, project, t)
		if errors.Is(err, ErrBranchVolumeUnavailable) || checkProject(project) != nil {
			*t = JobTree{ProjectKey: projectKey, JobID: t.JobID, Root: t.Root, Presence: VolumeUnavailable}
		} else if err != nil {
			return nil, err
		}
		out = append(out, *t)
	}
	return out, nil
}

func inspectJobTree(ctx context.Context, project *os.Root, tree *JobTree) error {
	meta, err := workerplacement.OpenDirectory(project, tree.JobID+enginepaths.JobMetaDirSuffix)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if meta != nil {
		defer func() { _ = meta.Close() }()
		if m, err := loadHeldMeta(meta); err == nil {
			if layout, err := layoutFromJobMeta(m); err == nil {
				tree.Roots = layout.Roots
			}
		}
	}
	// A mount's bytes are not the tree's, and a dead one fails every stat beneath it.
	if tree.Presence != TreePresent {
		return nil
	}
	tree.LastUsed, err = branchStamp(meta)
	if err != nil {
		return err
	}
	if err := refuseMountedProject(project, tree.JobID); err != nil {
		if errors.Is(err, ErrBranchMounted) {
			return nil
		}
		return err
	}
	if tree.LastUsed.IsZero() {
		info, err := adapter.BoundedLstatIn(project, tree.JobID)
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return os.ErrInvalid
		}
		tree.LastUsed = info.ModTime()
	}
	size, err := treeAllocatedBytes(ctx, project, tree.JobID)
	if err != nil {
		return err
	}
	tree.AllocatedBytes = size
	if meta != nil {
		pristine, err := treeAllocatedBytes(ctx, meta, filepath.Base(enginepaths.PristineTreeForBranchRoot(tree.Root)))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		tree.AllocatedBytes += pristine
	}
	return nil
}

func treeAllocatedBytes(ctx context.Context, parent *os.Root, name string) (int64, error) {
	root, err := workerplacement.OpenDirectory(parent, name)
	if err != nil {
		return 0, err
	}
	defer func() { _ = root.Close() }()
	var total int64
	err = sandbox.SurveyWalkIn(ctx, root, func(entry sandbox.SurveyEntry) (sandbox.SurveyAction, error) {
		if entry.IsDir {
			return sandbox.SurveyContinue, nil
		}
		info, err := entry.DirEntry.Info()
		if err != nil {
			return sandbox.SurveyContinue, err
		}
		allocation := fspath.EntryAllocation(info)
		bytes := info.Size()
		if allocation.Known {
			bytes = allocation.Bytes
		}
		total += max(bytes, 0)
		return sandbox.SurveyContinue, nil
	})
	return total, err
}

// validProjectKey recognizes the directories branch storage keeps per project root.
func validProjectKey(key string) bool {
	if len(key) != 16 {
		return false
	}
	for _, char := range key {
		if !strings.ContainsRune("0123456789abcdef", char) {
			return false
		}
	}
	return true
}
