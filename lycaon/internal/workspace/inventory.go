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
	trees, err := MeasureJobTrees(ctx, branchRoot)
	if err != nil {
		return recovery.LocalDataInventory{}, err
	}
	for _, t := range trees {
		if t.Presence != TreePresent {
			continue
		}
		var bytes int64
		if t.Measured {
			bytes = t.AllocatedBytes
		}
		inv.Entries = append(inv.Entries, recovery.InventoryEntry{
			ID:        "branch-" + t.ProjectKey + "-" + t.JobID,
			Bucket:    classifyBranchTree(coord, t.JobID),
			WorkerID:  t.JobID,
			Path:      t.Root,
			Bytes:     bytes,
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
// disk or evicted down to its .meta record. Listing reports identity and
// presence only, without walking or measuring worker files.
type JobTree struct {
	ProjectKey string
	JobID      string
	Root       string
	Presence   TreePresence
}

// MeasuredJobTree is one listed worker branch together with its on-disk
// measurement. When Measured is false on a present tree, either the tree,
// its pristine sibling, or its metadata could not be read completely; callers
// must keep the folder and must not treat AllocatedBytes as its full size.
type MeasuredJobTree struct {
	JobTree
	// AllocatedBytes is the allocated on-disk size of a present tree, not its
	// logical size. Valid only when Measured is true.
	AllocatedBytes int64
	LastUsed       time.Time
	// Measured reports whether AllocatedBytes and LastUsed were completely
	// observed for a present tree (and its pristine sibling, when present).
	Measured bool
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

// ListJobTrees lists every branch under branchRoot and the registered
// placement folders, across projects, without walking or measuring worker files.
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

// MeasureJobTrees lists every branch under branchRoot and the registered
// placement folders and measures each present branch's allocated size and
// last-used timestamp. A folder that cannot be measured completely stays in
// the result with Measured == false so other folders are still handled.
func MeasureJobTrees(ctx context.Context, branchRoot string) ([]MeasuredJobTree, error) {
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
	byBranch := map[string]MeasuredJobTree{}
	for _, branch := range volumes.PlacedBranches() {
		if !branch.Available && validBranchName(branch.JobID) {
			mergeMeasuredJobTree(byBranch, MeasuredJobTree{
				JobTree: JobTree{ProjectKey: branch.ProjectKey, JobID: branch.JobID, Root: branch.Root, Presence: VolumeUnavailable},
			}, false)
		}
	}
	err = visitBranchBases(volumes, branchRoot, func(base branchBase) error {
		trees, err := measureJobTreesUnder(ctx, base)
		if err != nil {
			return err
		}
		for _, tree := range trees {
			mergeMeasuredJobTree(byBranch, tree, base.id == "")
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	out := make([]MeasuredJobTree, 0, len(byBranch))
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

func mergeMeasuredJobTree(byBranch map[string]MeasuredJobTree, tree MeasuredJobTree, inState bool) {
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
	return listHeldProjectJobTrees(ctx, project, base, projectKey)
}

func listHeldProjectJobTrees(ctx context.Context, project *os.Root, base branchBase, projectKey string) ([]JobTree, error) {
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
		out = append(out, *t)
	}
	return out, nil
}

func measureJobTreesUnder(ctx context.Context, base branchBase) ([]MeasuredJobTree, error) {
	projects, err := fs.ReadDir(base.root.FS(), ".")
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []MeasuredJobTree
	for _, project := range projects {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !project.IsDir() || !validProjectKey(project.Name()) {
			continue
		}
		trees, err := measureProjectJobTrees(ctx, base, project.Name())
		if err != nil {
			return nil, err
		}
		out = append(out, trees...)
	}
	return out, nil
}

func measureProjectJobTrees(ctx context.Context, base branchBase, projectKey string) ([]MeasuredJobTree, error) {
	project, err := workerplacement.OpenDirectory(base.root, projectKey)
	if err != nil {
		return nil, err
	}
	defer func() { _ = project.Close() }()
	listed, err := listHeldProjectJobTrees(ctx, project, base, projectKey)
	if err != nil {
		return nil, err
	}
	out := make([]MeasuredJobTree, 0, len(listed))
	for _, tree := range listed {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		measured, err := measureJobTree(ctx, project, tree)
		if err != nil {
			return nil, err
		}
		out = append(out, measured)
	}
	return out, nil
}

func measureJobTree(ctx context.Context, project *os.Root, tree JobTree) (MeasuredJobTree, error) {
	out := MeasuredJobTree{JobTree: tree}
	// A mount's bytes are not the tree's, and a dead one fails every stat beneath it.
	if tree.Presence != TreePresent {
		out.Measured = true
		return out, nil
	}
	meta, err := workerplacement.OpenDirectory(project, tree.JobID+enginepaths.JobMetaDirSuffix)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		if errors.Is(err, ErrBranchVolumeUnavailable) || checkProject(project) != nil {
			out.Presence = VolumeUnavailable
		}
		return out, nil
	}
	if meta != nil {
		defer func() { _ = meta.Close() }()
	}
	out.LastUsed, err = branchStamp(meta)
	if err != nil {
		if errors.Is(err, ErrBranchVolumeUnavailable) || checkProject(project) != nil {
			out.Presence = VolumeUnavailable
		}
		return out, nil
	}
	if err := refuseMountedProject(project, tree.JobID); err != nil {
		if errors.Is(err, ErrBranchMounted) {
			out.Measured = true
			return out, nil
		}
		if errors.Is(err, ErrBranchVolumeUnavailable) || checkProject(project) != nil {
			out.Presence = VolumeUnavailable
		}
		return out, nil
	}
	if out.LastUsed.IsZero() {
		info, err := adapter.BoundedLstatIn(project, tree.JobID)
		if err != nil || !info.IsDir() {
			if errors.Is(err, ErrBranchVolumeUnavailable) || checkProject(project) != nil {
				out.Presence = VolumeUnavailable
			}
			return out, nil
		}
		out.LastUsed = info.ModTime()
	}
	workerSize, err := measureDirAllocatedBytes(ctx, project, tree.JobID)
	if err != nil {
		return MeasuredJobTree{}, err
	}
	if !workerSize.complete {
		if checkProject(project) != nil {
			out.Presence = VolumeUnavailable
		}
		return out, nil
	}
	var pristineBytes int64
	if meta != nil {
		pristineSize, err := measureDirAllocatedBytes(ctx, meta, filepath.Base(enginepaths.PristineTreeForBranchRoot(tree.Root)))
		if err != nil {
			return MeasuredJobTree{}, err
		}
		if !pristineSize.complete {
			if checkProject(project) != nil {
				out.Presence = VolumeUnavailable
			}
			return out, nil
		}
		pristineBytes = pristineSize.bytes
	}
	out.AllocatedBytes = workerSize.bytes + pristineBytes
	out.Measured = true
	return out, nil
}

type dirMeasurement struct {
	bytes    int64
	complete bool
}

// beforeMeasureEntry is a test hook invoked inside measureDirAllocatedBytes
// right before reading an entry's metadata.
var beforeMeasureEntry func(dirName, relPath string)

// measureDirAllocatedBytes returns the allocated size of name under parent.
// Only opening name itself returning os.ErrNotExist answers absent (0, complete).
// Every error inside the walk reports complete == false for this folder. A
// canceled context returns ctx.Err() directly.
func measureDirAllocatedBytes(ctx context.Context, parent *os.Root, name string) (dirMeasurement, error) {
	if err := ctx.Err(); err != nil {
		return dirMeasurement{}, err
	}
	root, err := workerplacement.OpenDirectory(parent, name)
	if errors.Is(err, os.ErrNotExist) {
		return dirMeasurement{bytes: 0, complete: true}, nil
	}
	if err != nil {
		return dirMeasurement{complete: false}, nil
	}
	defer func() { _ = root.Close() }()
	var total int64
	err = sandbox.SurveyWalkIn(ctx, root, func(entry sandbox.SurveyEntry) (sandbox.SurveyAction, error) {
		if err := ctx.Err(); err != nil {
			return sandbox.SurveyStop, err
		}
		if hook := beforeMeasureEntry; hook != nil {
			hook(name, entry.Rel)
		}
		if entry.IsDir {
			return sandbox.SurveyContinue, nil
		}
		info, err := entry.DirEntry.Info()
		if err != nil {
			return sandbox.SurveyStop, err
		}
		allocation := fspath.EntryAllocation(info)
		bytes := info.Size()
		if allocation.Known {
			bytes = allocation.Bytes
		}
		total += max(bytes, 0)
		return sandbox.SurveyContinue, nil
	})
	if ctx.Err() != nil {
		return dirMeasurement{}, ctx.Err()
	}
	if err != nil {
		return dirMeasurement{complete: false}, nil
	}
	return dirMeasurement{bytes: total, complete: true}, nil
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
