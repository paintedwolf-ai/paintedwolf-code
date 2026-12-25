//go:build darwin || linux

package recovery_test

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testvolume"
)

// A landed parent result that renamed a file or its folder only in its case is landed exactly while
// the project has the new spelling.
func TestParentThatChangedOnlyTheCaseIsLanded(t *testing.T) {
	volume, ran := testvolume.New(t, testvolume.Folding)
	if ran {
		return
	}
	if !layeredfs.ProbeNameFolding(volume.Dir(t, "probe")).Case {
		t.Skip("this volume does not ignore case")
	}
	for _, test := range []struct{ name, file, from, to string }{
		{"file", "Name", "Name", "name"},
		{"folder", "Dir/a", "Dir", "dir"},
	} {
		t.Run(test.name, func(t *testing.T) {
			fx := newRecoveryFixture(t)
			project := volume.Dir(t, "project-"+test.name)
			file := filepath.Join(project, filepath.FromSlash(test.file))
			testutil.FailErr(t, "create folder", os.MkdirAll(filepath.Dir(file), 0o755))
			testutil.FailErr(t, "write file", os.WriteFile(file, []byte("base"), 0o640))
			root := layeredfs.RootSpec{ID: "primary", Label: "primary", TrunkPath: project, IsPrimary: true}
			publish := func(id string, parents []string, work func(*layeredfs.Core) error) {
				core, err := layeredfs.New(layeredfs.Config{ViewID: id, BackingDir: t.TempDir(), Roots: []layeredfs.RootSpec{root}})
				testutil.FailErr(t, "new core "+id, err)
				defer func() { _ = core.ReleaseView() }()
				testutil.FailErr(t, "work of "+id, work(core))
				publisher, err := checkpoint.NewPublisher(checkpoint.PublisherConfig{
					Core: core, Store: fx.cpStore, WorkerID: "worker-" + id, TaskID: "task", ProjectID: "project", SourceGeneration: "gen",
					SelectedRoots: []layeredfs.RootSpec{root}, ParentCheckpoints: parents,
				})
				testutil.FailErr(t, "publisher "+id, err)
				_, err = publisher.Publish(t.Context(), checkpoint.PublishRequest{CheckpointID: id})
				testutil.FailErr(t, "publish "+id, err)
			}
			publish("parent", nil, func(core *layeredfs.Core) error {
				return core.Rename(layeredfs.QualifiedPath{RootID: "primary", Rel: test.from}, layeredfs.QualifiedPath{RootID: "primary", Rel: test.to})
			})
			publish("child", []string{"parent"}, func(core *layeredfs.Core) error {
				_, err := core.WriteFile(layeredfs.QualifiedPath{RootID: "primary", Rel: "other"}, []byte("child"), 0o640)
				return err
			})
			testutil.FailErr(t, "record landing", fx.coord.RecordCheckpointLanded(recovery.LandingReceipt{
				CheckpointID: "parent", TransactionID: "tx-parent", WorkerID: "worker-parent", ProjectID: "project",
			}))
			promoter, err := checkpoint.NewPromoter(checkpoint.PromoterConfig{Store: fx.cpStore, TargetRoots: map[string]string{"primary": project}, PrimaryRoot: "primary"})
			testutil.FailErr(t, "promoter", err)
			respell := func(from, to string) {
				between := filepath.Join(project, "between")
				testutil.FailErr(t, "rename", os.Rename(filepath.Join(project, from), between))
				testutil.FailErr(t, "rename", os.Rename(between, filepath.Join(project, to)))
			}
			expect := func(state string, landed []string) {
				plan, err := fx.coord.ResolveStackedPromotionPlan(t.Context(), recovery.StackedPromotionRequest{
					ChildCheckpointID: "child", TargetRoots: map[string]string{"primary": project}, Promoter: promoter,
				})
				testutil.FailErr(t, "plan, "+state, err)
				if !slices.Equal(plan.LandedAncestors, landed) {
					t.Errorf("%s: landed = %v, want %v", state, plan.LandedAncestors, landed)
				}
			}
			respell(test.from, test.to)
			expect("landed", []string{"parent"})
			respell(test.to, test.from)
			expect("rename taken back", nil)
		})
	}
}
