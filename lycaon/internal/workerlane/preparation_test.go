package workerlane

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
)

type retainedPreparation struct {
	*barrierWorkspaces
	refused bool
}

func (w *retainedPreparation) DestroyWorkerWorkspace(context.Context, *workspace.Binding) error {
	w.refused = true
	return workspace.ErrBranchRetained
}

func TestUnpublishedPreparationCannotSupplyAnotherRound(t *testing.T) {
	for _, failure := range []string{"snapshot", "read", "record"} {
		for _, next := range []string{"same", "restart"} {
			t.Run(failure+"/"+next, func(t *testing.T) {
				f := newRealReconcileFixture(t)
				ws := &retainedPreparation{barrierWorkspaces: f.ws}
				lanes := New(ws, f.records)
				lanes.SetSnapshotter(func(context.Context, string) (*workspacebaseline.SourceSnapshot, error) {
					return &workspacebaseline.SourceSnapshot{}, nil
				})
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				req := Request{
					Actor: f.actor, Op: workerrecords.Op{ID: "prepare"}, WorkerID: f.workerID,
					ProjectID: "project", Facts: Facts{Write: true}, Roots: f.roots, ActiveRootID: projectroot.SingleRootID,
				}
				var orphan string
				ws.onCreated = func(_ string, binding *workspace.Binding) error {
					orphan = binding.Root
					switch failure {
					case "snapshot":
						return os.Mkdir(filepath.Join(enginepaths.MetaDirForBranchRoot(orphan), "source-snapshot.json"), 0o700)
					case "read":
						cancel()
					}
					return nil
				}
				if failure == "record" {
					req.Op.ID = ""
				}
				_, err := lanes.Admit(ctx, req)
				if orphan == "" || err == nil || failure == "record" && !errors.Is(err, workerrecords.ErrOperationRequired) ||
					failure == "read" && !errors.Is(err, context.Canceled) || failure != "record" && !ws.refused {
					t.Fatalf("interruption: root=%q refused=%t error=%v", orphan, ws.refused, err)
				}
				if _, ok, err := f.records.LatestPreparation(t.Context(), f.actor, f.workerID); ok || err != nil {
					t.Fatalf("unexpected preparation: recorded=%t error=%v", ok, err)
				}
				if failure == "snapshot" {
					testutil.FailErr(t, "clear snapshot obstruction", os.Remove(filepath.Join(enginepaths.MetaDirForBranchRoot(orphan), "source-snapshot.json")))
				}
				testutil.FailErr(t, "change source", os.WriteFile(filepath.Join(f.primaryDir, "hello.txt"), []byte("new"), 0o644))
				ws.onCreated = nil
				if next == "restart" {
					lanes = New(workspace.NewManager(f.sandboxRoot, platform.NewSelector(platform.Config{}), workspace.Filesystem{}), f.records)
				}
				req.Op.ID = "prepare"
				b, err := lanes.Admit(t.Context(), req)
				testutil.FailErr(t, "prepare again", err)
				data, err := os.ReadFile(filepath.Join(b.Root, "hello.txt"))
				testutil.FailErr(t, "read next branch", err)
				if string(data) != "new" || b.Generation != 1 {
					t.Fatalf("next branch has %q at generation %d", data, b.Generation)
				}
				_, err = workspace.ReconcileStaleSandboxes(t.Context(), f.sandboxRoot, f.primaryDir, nil, f.records.ReferencedBranchNames)
				testutil.FailErr(t, "reconcile", err)
				if _, err := os.Lstat(orphan); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("unrecorded branch remains: %v", err)
				}
				if _, err := os.Stat(b.Root); err != nil {
					t.Fatalf("recorded branch lost: %v", err)
				}
			})
		}
	}
}
