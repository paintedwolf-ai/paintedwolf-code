package workspace

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/layeredfs/consumer"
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

// BranchEvidence names the records selected for this round, never the
// most recent result of another job sharing the same folder.
type BranchEvidence struct {
	Baseline, Overlay string
	Checkpoint        *checkpoint.Manifest
	Roots             []projectroot.RootRef
}

type BranchChanges struct {
	Paths []string
	Roots []projectroot.RootRef
}

// InspectBranch compares the current tree with its own base. A published
// result answers review, but cannot by itself prove the tree disposable.
func InspectBranch(ctx context.Context, root string, use BranchUse, evidence BranchEvidence) (BranchChanges, error) {
	if err := ctx.Err(); err != nil {
		return BranchChanges{}, err
	}
	switch use {
	case ReleaseSavedBranch, ReleaseLandedBranch:
		return BranchChanges{}, accountBranchFiles(ctx, root, use, evidence)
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
			out := BranchChanges{Roots: roots}
			for _, entry := range evidence.Checkpoint.Entries {
				q := entry.Path
				if _, err := projectroot.ActiveRoot(roots, q.RootID); err != nil {
					return BranchChanges{}, err
				}
				out.Paths = append(out.Paths, projectroot.BaselineDisplayPath(roots, q.RootID, q.Rel))
			}
			return out, nil
		}
	case SettleBranch, ReleaseEmptyBranch:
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
	paths, layered, err := viewChanges(ctx, root)
	if err != nil {
		return BranchChanges{}, err
	}
	if !layered {
		baseline, err := workspacebaseline.Open(ctx, evidence.Baseline, workspacebaseline.ContentStore(evidence.Baseline))
		if err != nil {
			return BranchChanges{}, err
		}
		defer func() { _ = baseline.Close() }()
		paths, err = baseline.Changes(ctx, roots, root)
		if err != nil {
			return BranchChanges{}, err
		}
	} else if use != ReviewBranch {
		// A view reopened only for browsing cannot publish private repositories.
		branchClaimsMu.RLock()
		view := branchClaimStates[filepath.Clean(root)].layered
		branchClaimsMu.RUnlock()
		if view == nil {
			return BranchChanges{}, fmt.Errorf("branch %s has no checkpoint publisher", root)
		}
	}
	if use == ReleaseEmptyBranch {
		if len(paths) != 0 {
			return BranchChanges{}, ErrBranchRetained
		}
		if err := accountBranchFiles(ctx, root, use, BranchEvidence{Baseline: evidence.Baseline}); err != nil {
			return BranchChanges{}, err
		}
	}
	return BranchChanges{Paths: paths, Roots: roots}, nil
}

func viewChanges(ctx context.Context, root string) ([]string, bool, error) {
	if eng, ok := consumer.LookupBranchEngine(root); ok && eng != nil {
		paths, err := eng.DivergenceRelativePaths(ctx, "")
		return paths, true, err
	}
	return materializedDivergencePaths(ctx, root)
}

func accountBranchFiles(ctx context.Context, root string, use BranchUse, evidence BranchEvidence) error {
	meta, err := LoadJobMeta(enginepaths.MetaDirForBranchRoot(root))
	if err != nil {
		return err
	}
	if meta.PreparationKind == adapter.PreparationMounted {
		// Only the runtime settler can release a mount and its backing.
		return nil
	}
	layout, err := layoutFromJobMeta(meta)
	if err != nil {
		return err
	}
	proof := workspacebaseline.DisposalProof{
		Baseline: evidence.Baseline, Overlay: evidence.Overlay, Landed: use == ReleaseLandedBranch,
	}
	if m := evidence.Checkpoint; m != nil {
		proof.Checkpoint = make(map[workspacebaseline.ProvenFile]bool, len(m.Entries))
		for _, entry := range m.Entries {
			if entry.Deleted {
				continue
			}
			body := entry.Final.SHA256
			if entry.Final.Mode&os.ModeSymlink != 0 {
				body = entry.Final.LinkTarget
			}
			proof.Checkpoint[workspacebaseline.ProvenFile{
				RootID: entry.Path.RootID, Rel: entry.Path.Rel, Mode: entry.Final.Mode, Body: body,
			}] = true
		}
	}
	return workspacebaseline.VerifyDisposal(ctx, layout.Roots, root, proof)
}
