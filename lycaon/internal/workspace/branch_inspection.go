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

// Review uses the round’s own record. Disposal may also compare files
// with a later checkpoint from the same physical folder.
type BranchEvidence struct {
	Baseline, Overlay string
	Checkpoint        *checkpoint.Manifest
	StartCheckpointID string
	ReviewCheckpoint  string
	Storage           *recovery.WorkingProof
	Roots             []projectroot.RootRef
}

type BranchChanges struct {
	Paths    []string
	Roots    []projectroot.RootRef
	verified verifiedTree
}

// InspectBranch compares the current tree with its own base. A published
// result answers review, but cannot by itself prove the tree disposable.
func InspectBranch(ctx context.Context, root string, use BranchUse, evidence BranchEvidence) (BranchChanges, error) {
	if err := ctx.Err(); err != nil {
		return BranchChanges{}, err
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
			paths := make([]layeredfs.QualifiedPath, 0, len(evidence.Checkpoint.Entries))
			for _, entry := range evidence.Checkpoint.Entries {
				paths = append(paths, entry.Path)
			}
			return branchChanges(roots, paths)
		}
	case ReleaseEmptyBranch:
		if evidence.Storage != nil {
			meta, err := LoadJobMeta(enginepaths.MetaDirForBranchRoot(root))
			if err != nil {
				return BranchChanges{}, err
			}
			if disconnectedMount(meta) {
				if meta.LastPublishedCheckpointID != "" {
					return BranchChanges{}, ErrBranchRetained
				}
				return accountBranchFiles(ctx, root, use, evidence)
			}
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
	qualified, layered, err := viewChanges(ctx, root, use, evidence)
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
		changes.Roots = roots
		changes.Paths, err = baseline.Changes(ctx, roots, root)
		if err != nil {
			return BranchChanges{}, err
		}
	}
	if layered && use == SettleBranch {
		// A view reopened only for browsing cannot publish private repositories.
		branchClaimsMu.RLock()
		view := branchClaimStates[filepath.Clean(root)].layered
		branchClaimsMu.RUnlock()
		if view == nil {
			return BranchChanges{}, fmt.Errorf("branch %s has no checkpoint publisher", root)
		}
	}
	if use == ReleaseEmptyBranch {
		if len(changes.Paths) != 0 {
			return BranchChanges{}, ErrBranchRetained
		}
		return accountBranchFiles(ctx, root, use, evidence)
	}
	return changes, nil
}

func branchChanges(roots []projectroot.RootRef, paths []layeredfs.QualifiedPath) (BranchChanges, error) {
	out := BranchChanges{Roots: roots}
	seen := make(map[string]bool, len(paths))
	for _, q := range paths {
		if _, err := projectroot.ActiveRoot(roots, q.RootID); err != nil {
			return BranchChanges{}, err
		}
		if q.Rel == "" || q.Rel == "." || consumer.IsInternalStoragePath(q.Rel) {
			continue
		}
		path := projectroot.BaselineDisplayPath(roots, q.RootID, q.Rel)
		if !seen[path] {
			seen[path] = true
			out.Paths = append(out.Paths, path)
		}
	}
	sort.Strings(out.Paths)
	return out, nil
}

func viewChanges(ctx context.Context, root string, use BranchUse, evidence BranchEvidence) ([]layeredfs.QualifiedPath, bool, error) {
	if start := evidence.StartCheckpointID; start != "" {
		paths, err := changesSincePublication(ctx, root, start)
		return paths, true, err
	}
	if eng, ok := consumer.LookupBranchEngine(root); ok && eng != nil {
		paths, err := eng.DivergencePaths(ctx)
		return paths, true, err
	}
	return materializedDivergencePaths(ctx, root, use, evidence.Storage)
}

func accountBranchFiles(ctx context.Context, root string, use BranchUse, evidence BranchEvidence) (BranchChanges, error) {
	meta, err := LoadJobMeta(enginepaths.MetaDirForBranchRoot(root))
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
	if err := BranchVolumeAvailable(root); err != nil {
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
	// A walk of surviving files cannot detect a deletion or a type
	// change that removed the last file. Compare the copy both ways.
	if meta.PreparationKind == adapter.PreparationMaterialized && use != ReleaseEmptyBranch {
		if err := verifyCopyChanges(ctx, root, evidence); err != nil {
			return BranchChanges{}, err
		}
	}
	var immediate *checkpoint.Manifest
	if len(parents) > 0 {
		immediate = &parents[0]
	}
	proof.Checkpoint = checkpointFiles(evidence.Checkpoint, immediate)
	repository := evidence.Checkpoint
	if repository == nil {
		repository = immediate
	}
	proof.Repositories, err = repositoryEvidence(ctx, root, layout.Roots, repository, true)
	if err != nil {
		return BranchChanges{}, err
	}
	digest, err := workspacebaseline.VerifyDisposal(ctx, layout.Roots, root, proof)
	if err != nil {
		return BranchChanges{}, err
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

func verifyCopyChanges(ctx context.Context, root string, evidence BranchEvidence) error {
	view, ok, err := materializedViewOf(ctx, root, evidence.Storage)
	if err != nil || !ok {
		return errors.Join(ErrBranchRetained, err)
	}
	var saved checkpoint.Manifest
	if evidence.Checkpoint != nil {
		saved = *evidence.Checkpoint
	}
	paths, err := comparePublication(ctx, view, saved)
	if err != nil || len(paths) != 0 {
		return errors.Join(ErrBranchRetained, err)
	}
	return nil
}

// Earlier layers can be hidden by changes to a containing directory.
func checkpointFiles(current, immediate *checkpoint.Manifest) map[workspacebaseline.ProvenFile]bool {
	files := make(map[workspacebaseline.ProvenFile]bool)
	seen := make(map[layeredfs.QualifiedPath]bool)
	add := func(m *checkpoint.Manifest) {
		for _, entry := range m.Entries {
			if seen[entry.Path] {
				continue
			}
			seen[entry.Path] = true
			if entry.Deleted {
				continue
			}
			body := entry.Final.SHA256
			if entry.Final.Mode&os.ModeSymlink != 0 {
				body = entry.Final.LinkTarget
			}
			files[workspacebaseline.ProvenFile{
				RootID: entry.Path.RootID, Rel: entry.Path.Rel, Mode: entry.Final.Mode, Body: body,
			}] = true
		}
	}
	if current != nil {
		add(current)
	}
	if immediate != nil {
		add(immediate)
	}
	return files
}
