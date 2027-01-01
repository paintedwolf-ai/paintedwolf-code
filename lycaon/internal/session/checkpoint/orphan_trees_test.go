package checkpoint

import (
	"context"
	"os"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/testutil"
)

type heldRoots []string

func (r heldRoots) HoldRoots(_ context.Context, fn func([]string) error) error { return fn(r) }

// attachingRoots attaches a folder as soon as the roots were read once.
type attachingRoots struct {
	roots  heldRoots
	attach func() string
}

func (r *attachingRoots) HoldRoots(ctx context.Context, fn func([]string) error) error {
	err := r.roots.HoldRoots(ctx, fn)
	if r.attach != nil {
		r.roots = append(r.roots, r.attach())
		r.attach = nil
	}
	return err
}

func TestReconcileKeepsTheCheckpointsOfARootAttachedMeanwhile(t *testing.T) {
	for name, leftover := range map[string]bool{"new tree": false, "tree of an earlier project": true} {
		t.Run(name, func(t *testing.T) {
			stateRoot, folder, orphan := t.TempDir(), t.TempDir(), t.TempDir()
			tree := func(folder string) string {
				return enginepaths.ProjectCheckpointDir(enginepaths.SessionCheckpointsRootUnder(stateRoot), folder)
			}
			save := func(folder string) {
				testutil.FailErr(t, "save checkpoints", os.MkdirAll(tree(folder), 0o700))
			}
			save(orphan)
			if leftover {
				save(folder)
			}
			removed, err := ReconcileRoots(t.Context(), stateRoot, &attachingRoots{attach: func() string {
				save(folder)
				return folder
			}})
			testutil.FailErr(t, "reconcile", err)
			left, err := os.ReadDir(enginepaths.SessionCheckpointsRootUnder(stateRoot))
			testutil.FailErr(t, "list trees", err)
			if _, err := os.Stat(tree(folder)); err != nil || removed != 1 || len(left) != 1 {
				t.Fatalf("attached tree: %v; removed %d, left %d, want 1 and 1", err, removed, len(left))
			}
		})
	}
}
