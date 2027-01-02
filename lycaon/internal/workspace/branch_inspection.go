package workspace

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/layeredfs/consumer"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
)

type BranchUse uint8

const (
	ReviewBranch BranchUse = iota + 1
	SettleBranch
	ReleaseEmptyBranch
	ReleaseSavedBranch
	ReleaseLandedBranch
)

// Review uses the round’s own record. A later publication prevents copy removal.
type BranchEvidence struct {
	StateRoot         string
	Baseline, Overlay string
	Checkpoint        *checkpoint.Manifest
	StartCheckpointID string
	ReviewCheckpoint  string
	Storage           *recovery.WorkingProof
	Roots             []projectroot.RootRef
}

type BranchEntry struct {
	Path    string
	Kind    layeredfs.EntryKind
	Deleted bool
}

type BranchChanges struct {
	Entries     []BranchEntry
	Roots       []projectroot.RootRef
	RefsChanged bool
	verified    verifiedTree
}

func (changes BranchChanges) Paths() []string {
	paths := make([]string, len(changes.Entries))
	for i, entry := range changes.Entries {
		paths[i] = entry.Path
	}
	return paths
}

// InspectBranch compares the current tree with its own base. A published
// result answers review, but cannot by itself prove the tree disposable.
func InspectBranch(ctx context.Context, root string, use BranchUse, evidence BranchEvidence) (BranchChanges, error) {
	return inspectBranchWith(ctx, root, use, evidence, func() ([]layeredfs.PathChange, bool, error) {
		return viewChanges(ctx, root, use, evidence)
	}, func(checkRefs bool) (bool, error) {
		// A view reopened only for browsing cannot publish private repositories.
		rec, leave, err := enterFolder(ctx, root, sharedUse)
		if err != nil {
			return false, err
		}
		defer leave()
		return branchRefsChanged(ctx, root, rec, evidence, checkRefs)
	})
}

// InspectHeldBranch is InspectBranch for a caller that already holds the folder gate.
func InspectHeldBranch(ctx context.Context, held HeldFolder, use BranchUse, evidence BranchEvidence) (BranchChanges, error) {
	if held.root == "" {
		return BranchChanges{}, ErrBranchRetained
	}
	return inspectBranchWith(ctx, held.root, use, evidence, func() ([]layeredfs.PathChange, bool, error) {
		return heldViewChanges(ctx, held, use, evidence)
	}, func(checkRefs bool) (bool, error) {
		return branchRefsChanged(ctx, held.root, recordedFolder(held.root), evidence, checkRefs)
	})
}

func branchRefsChanged(ctx context.Context, root string, rec branchClaimRecord, evidence BranchEvidence, checkRefs bool) (bool, error) {
	if rec.layered == nil {
		return false, fmt.Errorf("branch %s has no checkpoint publisher", root)
	}
	if !checkRefs {
		return false, nil
	}
	return rec.layered.refsChanged(ctx, root, evidence)
}

func inspectBranchWith(
	ctx context.Context,
	root string,
	use BranchUse,
	evidence BranchEvidence,
	readView func() ([]layeredfs.PathChange, bool, error),
	readRefs func(checkRefs bool) (bool, error),
) (BranchChanges, error) {
	if err := ctx.Err(); err != nil {
		return BranchChanges{}, err
	}
	if evidence.StateRoot == "" && (use != ReviewBranch || evidence.Checkpoint == nil || len(evidence.Roots) == 0) {
		return BranchChanges{}, errors.New("worker inspection requires the installation state folder")
	}
	switch use {
	case ReleaseSavedBranch, ReleaseLandedBranch:
		return accountBranchFiles(ctx, root, use, evidence)
	case ReviewBranch:
		if evidence.Checkpoint != nil {
			roots := evidence.Roots
			if len(roots) == 0 {
				var err error
				roots, err = LoadBranchRoots(root)
				if err != nil {
					return BranchChanges{}, err
				}
			}
			entries := make([]layeredfs.PathChange, 0, len(evidence.Checkpoint.Entries))
			for _, entry := range evidence.Checkpoint.Entries {
				entries = append(entries, layeredfs.PathChange{
					Path: entry.Path, Deleted: entry.Deleted,
					Kind: layeredfs.ObservedKind(entry.Kind, entry.Base.Kind, entry.Deleted),
				})
			}
			return branchChanges(roots, entries)
		}
	case ReleaseEmptyBranch:
		meta, err := ReadBranchMeta(evidence.StateRoot, root)
		if err != nil {
			return BranchChanges{}, err
		}
		if disconnectedMount(meta) || meta.PreparedViewID != "" || meta.SelectionReason != "" {
			if disconnectedMount(meta) && meta.LastPublishedCheckpointID != "" {
				return BranchChanges{}, ErrBranchRetained
			}
			return accountBranchFiles(ctx, root, use, evidence)
		}
	case SettleBranch:
	default:
		return BranchChanges{}, fmt.Errorf("unknown worker branch use %d", use)
	}
	roots := evidence.Roots
	if use != ReviewBranch || len(roots) == 0 {
		layout, err := LoadBranchLayout(root)
		if err != nil {
			return BranchChanges{}, err
		}
		roots = layout.Roots
	}
	qualified, layered, err := readView()
	if err != nil {
		return BranchChanges{}, err
	}
	var changes BranchChanges
	if layered {
		changes, err = branchChanges(roots, qualified)
		if err != nil {
			return BranchChanges{}, err
		}
	} else {
		baseline, err := workspacebaseline.Open(ctx, evidence.Baseline, workspacebaseline.ContentStore(evidence.Baseline))
		if err != nil {
			return BranchChanges{}, err
		}
		defer func() { _ = baseline.Close() }()
		files, err := baseline.ChangeSet(ctx, roots, root)
		if err != nil {
			return BranchChanges{}, err
		}
		changes, err = BaselineChanges(roots, files)
		if err != nil {
			return BranchChanges{}, err
		}
	}
	if layered && use == SettleBranch {
		changes.RefsChanged, err = readRefs(len(changes.Entries) == 0)
		if err != nil {
			return BranchChanges{}, err
		}
	}
	if use == ReleaseEmptyBranch {
		if len(changes.Entries) != 0 {
			return BranchChanges{}, ErrBranchRetained
		}
		return accountBranchFiles(ctx, root, use, evidence)
	}
	return changes, nil
}

// BaselineChanges uses the recorded type, including the original type of a removed entry.
func BaselineChanges(roots []projectroot.RootRef, files []workspacebaseline.Change) (BranchChanges, error) {
	changes := BranchChanges{Roots: roots}
	for _, file := range files {
		kind := layeredfs.KindFromMode(file.FileType)
		if kind == "" || kind.IsSpecial() {
			return BranchChanges{}, fmt.Errorf("unsupported file type %v at %s", file.FileType, file.Path)
		}
		changes.Entries = append(changes.Entries, BranchEntry{Path: file.Path, Kind: kind, Deleted: file.Kind == workspacebaseline.ChangeDeleted})
	}
	return changes, nil
}

func branchChanges(roots []projectroot.RootRef, changes []layeredfs.PathChange) (BranchChanges, error) {
	out := BranchChanges{Roots: roots}
	display := func(q layeredfs.QualifiedPath) (string, error) {
		if _, err := projectroot.ActiveRoot(roots, q.RootID); err != nil {
			return "", err
		}
		if q.Rel == "" || q.Rel == "." || sandbox.OmitWorkerPath(q.Rel) {
			return "", nil
		}
		return projectroot.BaselineDisplayPath(roots, q.RootID, q.Rel), nil
	}
	for _, change := range changes {
		path, err := display(change.Path)
		if err != nil {
			return BranchChanges{}, err
		}
		if path == "" {
			continue
		}
		entry := BranchEntry{Path: path, Kind: change.Kind, Deleted: change.Deleted}
		switch entry.Kind {
		case layeredfs.EntryRegular, layeredfs.EntryDirectory, layeredfs.EntrySymlink:
			out.Entries = append(out.Entries, entry)
		default:
			return BranchChanges{}, fmt.Errorf("unknown entry kind %q at %s", entry.Kind, entry.Path)
		}
	}
	sort.Slice(out.Entries, func(i, j int) bool { return out.Entries[i].Path < out.Entries[j].Path })
	return out, nil
}

func viewChanges(ctx context.Context, root string, use BranchUse, evidence BranchEvidence) ([]layeredfs.PathChange, bool, error) {
	if start := evidence.StartCheckpointID; start != "" {
		paths, err := changesSincePublication(ctx, evidence.StateRoot, root, start)
		return paths, true, err
	}
	if eng, ok := consumer.LookupBranchEngine(root); ok && eng != nil {
		paths, err := eng.DivergenceChanges()
		return paths, true, err
	}
	return materializedChanges(ctx, evidence.StateRoot, root, use, evidence.Storage)
}

func heldViewChanges(ctx context.Context, held HeldFolder, use BranchUse, evidence BranchEvidence) ([]layeredfs.PathChange, bool, error) {
	if start := evidence.StartCheckpointID; start != "" {
		paths, err := changesSincePublicationIn(ctx, evidence.StateRoot, held, start)
		return paths, true, err
	}
	if eng, ok := consumer.LookupBranchEngine(held.root); ok && eng != nil {
		paths, err := eng.DivergenceChanges()
		return paths, true, err
	}
	return materializedChangesIn(ctx, evidence.StateRoot, held, use, evidence.Storage)
}

func accountBranchFiles(ctx context.Context, root string, use BranchUse, evidence BranchEvidence) (BranchChanges, error) {
	meta, err := ReadBranchMeta(evidence.StateRoot, root)
	if err != nil {
		return BranchChanges{}, err
	}
	if err := RefuseMountedBranch(root); err != nil {
		return BranchChanges{}, err
	}
	layout, err := layoutFromJobMeta(meta)
	if err != nil {
		return BranchChanges{}, err
	}
	if err := BranchVolumeAvailable(evidence.StateRoot, root); err != nil {
		return BranchChanges{}, err
	}
	switch meta.folderState() {
	case folderMaterialized, folderMounted, folderSettled:
	case folderUnknown, folderUnfinished:
		return BranchChanges{}, ErrBranchRetained
	case folderCleared:
		if _, err := os.Lstat(root); errors.Is(err, os.ErrNotExist) {
			return BranchChanges{Roots: layout.Roots}, nil
		} else if err != nil {
			return BranchChanges{}, err
		}
		return BranchChanges{}, fmt.Errorf("%w: a folder appeared after eviction", ErrBranchRetained)
	}
	if !meta.permitsCopyRemoval(evidence) {
		return BranchChanges{}, ErrBranchRetained
	}
	if disconnectedMount(meta) {
		if err := verifyMountStorage(root, meta, evidence.Storage); err != nil {
			return BranchChanges{}, err
		}
	}
	identity, err := fspath.EntryIdentity(root)
	if err != nil {
		return BranchChanges{}, err
	}
	proof := workspacebaseline.DisposalProof{
		Baseline: evidence.Baseline, Overlay: evidence.Overlay, Landed: use == ReleaseLandedBranch,
	}
	prep, err := meta.checkedParents(ctx, root, evidence.Storage)
	if err != nil {
		return BranchChanges{}, err
	}
	parents := prep.Manifests
	if evidence.ReviewCheckpoint != "" && (len(parents) == 0 || parents[0].CheckpointID != evidence.ReviewCheckpoint) {
		return BranchChanges{}, ErrBranchRetained
	}
	repository := evidence.Checkpoint
	if repository == nil && len(parents) > 0 {
		repository = &parents[0]
	}
	proof.Repositories, err = repositoryEvidence(ctx, evidence.StateRoot, root, layout.Roots, repository, true)
	if err != nil {
		return BranchChanges{}, err
	}
	var before string
	if meta.PreparationKind == adapter.PreparationMaterialized && (meta.PreparedViewID != "" || meta.SelectionReason != "") {
		before, _, err = workspacebaseline.ReleasedDigest(ctx, root, proof.Repositories)
		if err != nil {
			return BranchChanges{}, err
		}
		proof.ProjectFiles, err = compareCopy(ctx, root, meta, layout.Roots, prep.Layers)
		if err != nil {
			return BranchChanges{}, errors.Join(ErrBranchRetained, err)
		}
	}
	digest, err := workspacebaseline.VerifyDisposal(ctx, layout.Roots, root, proof)
	if err != nil {
		return BranchChanges{}, err
	}
	if before != "" && before != digest {
		return BranchChanges{}, ErrBranchRetained
	}
	tree := verifiedTree{root: root, identity: identity}
	if err := tree.validate(); err != nil {
		return BranchChanges{}, err
	}
	meta.Preparing = ""
	meta.Release = &folderRelease{Identity: identity, Digest: digest}
	if err := WriteJobMeta(enginepaths.MetaDirForBranchRoot(root), meta); err != nil {
		return BranchChanges{}, err
	}
	return BranchChanges{verified: tree, Roots: layout.Roots}, nil
}

// The serving adapter may already be gone. Capture privately against the
// retained preparation, including its parent layers, without publishing.
func compareCopy(ctx context.Context, root string, meta JobMeta, roots []projectroot.RootRef, parents []layeredfs.ParentLayer) (map[layeredfs.QualifiedPath]bool, error) {
	grants := grantsForSources(roots)
	targets, err := branchTargetDirs(root, grants)
	if err != nil {
		return nil, err
	}
	var expected []adapter.PreparedRoot
	for _, g := range grants {
		pristine := filepath.Join(enginepaths.PristineTreeForBranchRoot(root), g.RootID)
		expected = append(expected, g.PreparedCopy(targets[g.RootID], pristine))
	}
	current, err := adapter.ReadCopyChanges(ctx, adapter.ReopenRequest{
		ViewID: meta.PreparedViewID, StatManifestPath: enginepaths.StatManifestForBranchRoot(root),
		RuntimeDir: filepath.Join(enginepaths.MetaDirForBranchRoot(root), enginepaths.WorkerReadCache.Name()), ParentLayers: parents,
	}, expected)
	if err != nil {
		return nil, err
	}
	project := make(map[layeredfs.QualifiedPath]bool)
	for _, ch := range current {
		if ch.Deleted || ch.Kind != layeredfs.EntryRegular || len(ch.Final.Xattrs) != 0 || len(ch.Base.Xattrs) != 0 ||
			len(ch.Final.HardLinkPaths) > 0 || ch.Base.Kind != layeredfs.EntryRegular && ch.Base.Kind != layeredfs.EntryAbsent {
			return nil, ErrBranchRetained
		}
		project[ch.Path] = true
	}
	return project, nil
}
