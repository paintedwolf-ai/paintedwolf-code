package workspace

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/fileclone"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/workerplacement"
)

// ErrBranchVolumeUnavailable reports a branch whose volume is absent. Its records
// stay; nothing is deleted or rebuilt until the volume returns.
var ErrBranchVolumeUnavailable = errors.New("worker branch volume is unavailable")

// BranchVolumeAvailable reports whether the volume holding branchRoot is
// currently present. It runs before anything creates directories under a placed
// branch, since a bare mount point would otherwise take them.
func BranchVolumeAvailable(stateRoot, branchRoot string) error {
	available, err := workerplacement.BranchAvailable(stateRoot, branchRoot)
	if err != nil {
		return err
	}
	if !available {
		return fmt.Errorf("%w: %s", ErrBranchVolumeUnavailable, branchRoot)
	}
	return nil
}

// existingBranchAncestor is the nearest existing directory above a branch, up to its branch base. A
// missing base means the volume holding it is gone, and nothing is created in its place.
func existingBranchAncestor(branchRoot string) (string, error) {
	base := enginepaths.WorkerBranchesRootOf(branchRoot)
	for dir := filepath.Dir(branchRoot); ; dir = filepath.Dir(dir) {
		_, err := os.Stat(dir)
		if err == nil {
			return dir, nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
		if dir == base || dir == filepath.Dir(dir) {
			return "", fmt.Errorf("%w: %s", ErrBranchVolumeUnavailable, branchRoot)
		}
	}
}

func probeSourcesClone(ctx context.Context, sources []string, stateRoot, dir string, clone func(string, string) (bool, error)) (bool, error) {
	folderChecked := false
	for _, root := range sources {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		sample, err := firstRegularFile(ctx, root, stateRoot)
		if err != nil {
			return false, err
		}
		var supported bool
		if sample != "" {
			supported, err = fileclone.SupportedFromUsing(ctx, sample, dir, clone)
		} else {
			if folderChecked {
				continue
			}
			supported, err = fileclone.SupportedAt(dir)
			folderChecked = true
		}
		if err != nil || !supported {
			return false, err
		}
	}
	return len(sources) > 0, nil
}

// placedBranchClonability re-derives a placed branch's clone answer when its view is rebuilt: the
// branch stays where it is, so only the sources' clone path to it is asked again. An evicted branch
// has no tree, so the probe asks the nearest directory above it, which is on the same volume.
func (m *Manager) placedBranchClonability(ctx context.Context, branchRoot string, sources []projectroot.RootRef) (workerplacement.Decision, error) {
	parent, err := existingBranchAncestor(branchRoot)
	if err != nil {
		return workerplacement.Decision{}, err
	}
	paths, err := workerSourcePaths(sources)
	if err != nil {
		return workerplacement.Decision{}, err
	}
	supported, err := probeSourcesClone(ctx, paths, m.stateRoot, parent, m.filesystem.CloneFile)
	return workerplacement.Decision{Clonable: supported}, err
}

func workerSourcePaths(sources []projectroot.RootRef) ([]string, error) {
	plane := confine.CurrentControlPlane()
	paths := make([]string, 0, len(sources))
	for _, source := range sources {
		if _, err := os.Stat(source.Path); err != nil {
			return nil, err
		}
		location, ok := fspath.CanonicalExistingPath(source.Path)
		if !ok || plane.Contains(location) {
			return nil, fmt.Errorf("%w: %s", layeredfs.ErrInvalidRoot, source.ID)
		}
		paths = append(paths, source.Path)
	}
	return paths, nil
}

func (m *Manager) decidePlacement(ctx context.Context, logicalRoot string, roots, sources []projectroot.RootRef) (workerplacement.Decision, error) {
	if strings.TrimSpace(m.branchRoot) == "" {
		return workerplacement.Decision{}, fmt.Errorf("worker branch root is unavailable")
	}
	sourcePaths, err := workerSourcePaths(sources)
	if errors.Is(err, fs.ErrNotExist) {
		return workerplacement.Decision{}, fmt.Errorf("%w: %w", layeredfs.ErrInvalidRoot, err)
	}
	if err != nil {
		return workerplacement.Decision{}, err
	}
	projectKey, jobID := branchIdentity(logicalRoot)
	return workerplacement.Decide(ctx, workerplacement.Request{
		ProjectKey:    projectKey,
		JobID:         jobID,
		StateRoot:     m.stateRoot,
		StateBranches: m.branchRoot,
		AttachedRoots: placementRoots(roots, sources),
		SourceRoots:   sourcePaths,
		Probe: func(ctx context.Context, dir string) (bool, error) {
			return probeSourcesClone(ctx, sourcePaths, m.stateRoot, dir, m.filesystem.CloneFile)
		},
	})
}

func placementRoots(roots, sources []projectroot.RootRef) []string {
	out := make([]string, 0, len(roots)+len(sources))
	for _, root := range roots {
		out = append(out, root.Path)
	}
	for _, source := range sources {
		out = append(out, source.Path)
	}
	return out
}

func branchIdentity(branchRoot string) (projectKey, jobID string) {
	branchRoot = filepath.Clean(branchRoot)
	return filepath.Base(filepath.Dir(branchRoot)), filepath.Base(branchRoot)
}

// forgetPlacedBranch clears what a placed branch keeps in the state folder.
func forgetPlacedBranch(ctx context.Context, stateRoot, branchRoot string) error {
	if enginepaths.WorkerPlacementFolderOf(branchRoot) == "" {
		return nil
	}
	// A failed preparation and a sweep can both arrive here without
	// having disposed of the physical worker.
	for _, path := range []string{branchRoot, enginepaths.MetaDirForBranchRoot(branchRoot)} {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			return err
		}
	}
	projectKey, jobID := branchIdentity(branchRoot)
	logical := filepath.Join(enginepaths.WorkerBranchesRootUnder(stateRoot), projectKey, jobID)
	project, err := openBranchProject(stateRoot, logical, true)
	if err != nil {
		return err
	}
	defer func() { _ = project.Close() }()
	locks, err := tryBranchRemoval(project, logical)
	if err != nil {
		return err
	}
	defer locks.close()
	// A reservation precedes its tree. Reopen the registered disk through
	// its marker under the logical leases before treating absence as final.
	physical, err := openBranchProject(stateRoot, branchRoot, false)
	if err == nil {
		defer func() { _ = physical.Close() }()
		if err := requireAbsentTree(physical, jobID); err != nil {
			return err
		}
		for _, suffix := range []string{branchUseLockSuffix, provisionLockSuffix} {
			if _, err := physical.Lstat(jobID + suffix); err == nil {
				return ErrBranchInUse
			} else if !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	clearLocks := false
	// A tree here came from restore, and this layout record is its own.
	if _, err := os.Lstat(logical); os.IsNotExist(err) {
		if result, err := removeLayoutMirror(ctx, stateRoot, branchRoot, logical); err != nil {
			reportMetadataOnce(ctx, enginepaths.MetaDirForBranchRoot(logical), err)
		} else if result == metadataGone {
			clearLocks = true
		}
	} else if err != nil {
		return err
	}
	if err := workerplacement.ForgetBranch(ctx, stateRoot, projectKey, jobID); err != nil {
		return err
	}
	if clearLocks {
		return locks.removeHeldLocks()
	}
	return nil
}

// Placement writes only a layout here. It has no authority over a
// restored checkpoint, another worker's record or additional files.
func removeLayoutMirror(ctx context.Context, stateRoot, physical, logical string) (metadataResult, error) {
	dir := enginepaths.MetaDirForBranchRoot(logical)
	info, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return metadataGone, nil
	}
	if err != nil {
		return metadataKept, err
	}
	if !info.IsDir() {
		return metadataKept, ErrBranchRetained
	}
	path := jobMetaPath(dir)
	info, err = os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return removeBranchMetadata(ctx, logical, mirrorMetadata, nil)
	}
	if err != nil {
		return metadataKept, err
	}
	if !info.Mode().IsRegular() {
		return metadataKept, ErrBranchRetained
	}
	key, job := branchIdentity(logical)
	root, placed, err := workerplacement.PhysicalBranchRoot(stateRoot, key, job)
	if err != nil {
		return metadataKept, err
	}
	if !placed || root != physical {
		return metadataKept, ErrBranchRetained
	}
	meta, err := readJobRecord(dir)
	if err != nil {
		return metadataKept, err
	}
	if !reflect.DeepEqual(meta, JobMeta{FormatVersion: JobMetaFormatV1, Roots: meta.Roots}) {
		return metadataKept, ErrBranchRetained
	}
	for _, source := range meta.Roots {
		if enginepaths.ProjectKey(source.Path) == key {
			return removeBranchMetadata(ctx, logical, mirrorMetadata, nil)
		}
	}
	return metadataKept, ErrBranchRetained
}

func listAllSandboxEntries(stateRoot, branchRoot, primaryDir string) (sandboxListing, error) {
	volumes, err := workerplacement.OpenVolumes(stateRoot)
	if err != nil {
		return sandboxListing{}, err
	}
	defer volumes.Close()
	var out sandboxListing
	key := enginepaths.ProjectKey(primaryDir)
	err = visitBranchBases(volumes, branchRoot, func(base branchBase) error {
		project, err := fspath.OpenDirectory(base.root, key, nil)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		out.projects = append(out.projects, project)
		candidates, err := base.sweepCandidates(project, key, base.registeredJobs()[key])
		if err != nil {
			return err
		}
		for job, present := range candidates {
			root := filepath.Join(project.Name(), job)
			if !present && base.id == "" && branchIsPlaced(stateRoot, root) {
				continue
			}
			out.jobs = append(out.jobs, sandboxDir{project: project, jobID: job, root: root, metadataOnly: !present})
		}
		return nil
	})
	return out, err
}

func branchIsPlaced(stateRoot, logicalRoot string) bool {
	projectKey, jobID := branchIdentity(logicalRoot)
	_, placed, err := workerplacement.PhysicalBranchRoot(stateRoot, projectKey, jobID)
	// An unreadable registry cannot prove a record is an orphan.
	return err != nil || placed
}

// A broad source can contain the state folder, including earlier branches.
func firstRegularFile(ctx context.Context, root, stateRoot string) (string, error) {
	excluded := ""
	if strings.TrimSpace(stateRoot) != "" {
		rel, err := filepath.Rel(fspath.CanonicalPath(root), fspath.CanonicalPath(stateRoot))
		if err != nil {
			return "", err
		}
		if filepath.IsLocal(rel) {
			excluded = rel
		}
	}
	tree, err := os.OpenRoot(root)
	if err != nil {
		return "", err
	}
	defer func() { _ = tree.Close() }()
	parents := fspath.ParentChain{Root: tree}
	defer parents.Close()
	sample, _, err := adapter.FirstRegularFile(ctx, root, func(path string, d fs.DirEntry) (bool, error) {
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return false, err
		}
		if d.IsDir() {
			return rel != excluded, nil
		}
		return readableSample(&parents, rel)
	})
	return sample, err
}

func readableSample(tree *fspath.ParentChain, rel string) (bool, error) {
	dir, err := tree.Parent(rel, false)
	if errors.Is(err, fs.ErrPermission) || errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil || dir == nil {
		return false, err
	}
	name := filepath.Base(rel)
	info, err := dir.Lstat(name)
	if errors.Is(err, fs.ErrPermission) || errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil || !info.Mode().IsRegular() {
		return false, err
	}
	file, err := fseffect.OpenRegularChild(dir, name, info)
	if errors.Is(err, fs.ErrPermission) || errors.Is(err, fs.ErrNotExist) || errors.Is(err, fseffect.ErrSymlink) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, file.Close()
}

// hiddenEnginePaths is engine storage a broad root can contain: the state folder and every
// reachable placement folder. A view never shows it and a materialization never copies it.
// hiddenEngineNames names engine storage a view hides wherever it appears: this engine's placement
// folder, which can be made on a volume after a view of it started.
func (m *Manager) hiddenEngineNames() []string {
	if strings.TrimSpace(m.stateRoot) == "" {
		return nil
	}
	return []string{enginepaths.WorkerPlacementDirName(os.Getuid(), m.stateRoot)}
}

func (m *Manager) hiddenEnginePaths() []string {
	if strings.TrimSpace(m.stateRoot) == "" {
		return nil
	}
	paths := []string{m.stateRoot}
	folders, err := workerplacement.AvailableFolders(m.stateRoot)
	if err != nil {
		return paths
	}
	for _, folder := range folders {
		paths = append(paths, folder.Path)
	}
	return paths
}
