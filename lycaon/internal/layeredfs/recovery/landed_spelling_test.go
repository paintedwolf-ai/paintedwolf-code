//go:build darwin || linux

package recovery_test

import (
	"encoding/json"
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

func TestStackedAncestorLandingEvidenceRules(t *testing.T) {
	runStackedAncestorEvidenceErrorCases(t)
	runStackedAncestorEvidenceStateCases(t)
	runStackedAncestorEvidenceLinkAndDetachCases(t)
}

func setupStackedAncestorEvidenceFixture(t *testing.T, seed func(project string), parentWork, childWork func(*layeredfs.Core) error) (*recoveryFixture, string, *checkpoint.Promoter) {
	t.Helper()
	fx := newRecoveryFixture(t)
	project := t.TempDir()
	seed(project)
	publish := stackedPublisher(t, fx, project)
	publish("parent", nil, parentWork)
	publish("child", []string{"parent"}, childWork)
	promoter, err := checkpoint.NewPromoter(checkpoint.PromoterConfig{Store: fx.cpStore, TargetRoots: map[string]string{"primary": project}, PrimaryRoot: "primary"})
	testutil.FailErr(t, "promoter", err)
	return fx, project, promoter
}

func runStackedAncestorEvidenceErrorCases(t *testing.T) {
	t.Helper()
	t.Run("unreadable_promotion_record_errors", func(t *testing.T) {
		fx, project, promoter := setupStackedAncestorEvidenceFixture(t,
			func(project string) {
				testutil.FailErr(t, "seed", os.WriteFile(filepath.Join(project, "a.txt"), []byte("base\n"), 0o644))
			},
			func(c *layeredfs.Core) error {
				_, err := c.WriteFile(layeredfs.QualifiedPath{RootID: "primary", Rel: "a.txt"}, []byte("parent\n"), 0o644)
				return err
			},
			func(c *layeredfs.Core) error {
				_, err := c.WriteFile(layeredfs.QualifiedPath{RootID: "primary", Rel: "b.txt"}, []byte("child\n"), 0o644)
				return err
			},
		)
		promDir := filepath.Join(fx.cpStore.RootDir(), "promotions")
		testutil.FailErr(t, "mkdir promotions", os.MkdirAll(promDir, 0o700))
		for _, raw := range []string{
			"{broken", "{}",
			`{"transaction_id":"tx-other","checkpoint_id":"parent","state":"applied","file_promotion_status":"completed","ref_import_status":"skipped"}`,
			`{"transaction_id":"tx-parent","checkpoint_id":"parent","state":"applied"}`,
		} {
			testutil.FailErr(t, "corrupt promotion record", os.WriteFile(filepath.Join(promDir, "tx-parent.json"), []byte(raw), 0o600))
			_, err := fx.coord.ResolveStackedPromotionPlan(t.Context(), recovery.StackedPromotionRequest{
				ChildCheckpointID: "child", TargetRoots: map[string]string{"primary": project}, Promoter: promoter,
			})
			if err == nil {
				t.Fatalf("accepted unreadable promotion record %s", raw)
			}
		}
	})

	t.Run("an earlier result where the project cannot be read still stands", func(t *testing.T) {
		for _, tc := range []string{"file", "folder_above", "deletion_folder"} {
			t.Run(tc, func(t *testing.T) {
				fx, project, promoter := setupStackedAncestorEvidenceFixture(t,
					func(project string) {
						testutil.FailErr(t, "mkdir sub", os.MkdirAll(filepath.Join(project, "sub"), 0o755))
						testutil.FailErr(t, "seed", os.WriteFile(filepath.Join(project, "sub", "a.txt"), []byte("base\n"), 0o644))
					},
					func(c *layeredfs.Core) error {
						if tc == "deletion_folder" {
							return c.Unlink(layeredfs.QualifiedPath{RootID: "primary", Rel: "sub/a.txt"}, false)
						}
						_, err := c.WriteFile(layeredfs.QualifiedPath{RootID: "primary", Rel: "sub/a.txt"}, []byte("parent\n"), 0o644)
						return err
					},
					func(c *layeredfs.Core) error {
						_, err := c.WriteFile(layeredfs.QualifiedPath{RootID: "primary", Rel: "b.txt"}, []byte("child\n"), 0o644)
						return err
					},
				)
				if tc == "file" {
					testutil.FailErr(t, "write parent", os.WriteFile(filepath.Join(project, "sub", "a.txt"), []byte("parent\n"), 0o644))
					testutil.FailErr(t, "chmod file 000", os.Chmod(filepath.Join(project, "sub", "a.txt"), 0o000))
					t.Cleanup(func() { _ = os.Chmod(filepath.Join(project, "sub", "a.txt"), 0o644) })
				} else {
					if tc == "deletion_folder" {
						testutil.FailErr(t, "remove", os.Remove(filepath.Join(project, "sub", "a.txt")))
					}
					testutil.FailErr(t, "chmod dir 000", os.Chmod(filepath.Join(project, "sub"), 0o000))
					t.Cleanup(func() { _ = os.Chmod(filepath.Join(project, "sub"), 0o755) })
				}
				plan, err := fx.coord.ResolveStackedPromotionPlan(t.Context(), recovery.StackedPromotionRequest{
					ChildCheckpointID: "child", TargetRoots: map[string]string{"primary": project}, Promoter: promoter,
				})
				testutil.FailErr(t, "plan", err)
				if !slices.Equal(plan.LandedAncestors, []string{"parent"}) || len(plan.Preview.Conflicts) != 0 {
					t.Fatalf("landed = %v, conflicts = %+v", plan.LandedAncestors, plan.Preview.Conflicts)
				}
			})
		}
	})
}

func runStackedAncestorEvidenceStateCases(t *testing.T) {
	t.Helper()
	t.Run("target_states_content_deleted_edited_perms_link_link_above", func(t *testing.T) {
		// Edited since / deleted since -> stays landed; back at base by content -> folded back in.
		fx, project, promoter := setupStackedAncestorEvidenceFixture(t,
			func(project string) {
				testutil.FailErr(t, "seed", os.WriteFile(filepath.Join(project, "a.txt"), []byte("base\n"), 0o644))
			},
			func(c *layeredfs.Core) error {
				_, err := c.WriteFile(layeredfs.QualifiedPath{RootID: "primary", Rel: "a.txt"}, []byte("parent\n"), 0o644)
				return err
			},
			func(c *layeredfs.Core) error {
				_, err := c.WriteFile(layeredfs.QualifiedPath{RootID: "primary", Rel: "b.txt"}, []byte("child\n"), 0o644)
				return err
			},
		)
		check := func(label string, wantLanded []string) {
			t.Helper()
			plan, err := fx.coord.ResolveStackedPromotionPlan(t.Context(), recovery.StackedPromotionRequest{
				ChildCheckpointID: "child", TargetRoots: map[string]string{"primary": project}, Promoter: promoter,
			})
			testutil.FailErr(t, "plan "+label, err)
			if !slices.Equal(plan.LandedAncestors, wantLanded) {
				t.Fatalf("%s: LandedAncestors = %v, want %v", label, plan.LandedAncestors, wantLanded)
			}
			if plan.Preview.BranchCheckpointID != "child" || plan.Preview.SourceCheckpointID() != "child" {
				t.Fatalf("%s: preview BranchCheckpointID=%q CheckpointID=%q", label, plan.Preview.BranchCheckpointID, plan.Preview.CheckpointID)
			}
		}
		// Edited since (differs from both base and final) -> stays landed.
		testutil.FailErr(t, "edit since", os.WriteFile(filepath.Join(project, "a.txt"), []byte("later edit\n"), 0o644))
		check("edited_since", []string{"parent"})
		// Deleted since -> stays landed.
		testutil.FailErr(t, "delete since", os.Remove(filepath.Join(project, "a.txt")))
		check("deleted_since", []string{"parent"})
		// Back at base by content -> folds parent back in.
		testutil.FailErr(t, "revert base", os.WriteFile(filepath.Join(project, "a.txt"), []byte("base\n"), 0o644))
		check("back_at_base_content", nil)
	})

	t.Run("back_at_base_by_permissions_only", func(t *testing.T) {
		fx, project, promoter := setupStackedAncestorEvidenceFixture(t,
			func(project string) {
				testutil.FailErr(t, "seed", os.WriteFile(filepath.Join(project, "a.txt"), []byte("same\n"), 0o644))
			},
			func(c *layeredfs.Core) error {
				mode := os.FileMode(0o755)
				_, err := c.SetAttr(layeredfs.QualifiedPath{RootID: "primary", Rel: "a.txt"}, layeredfs.SetAttrRequest{Mode: &mode})
				return err
			},
			func(c *layeredfs.Core) error {
				_, err := c.WriteFile(layeredfs.QualifiedPath{RootID: "primary", Rel: "b.txt"}, []byte("child\n"), 0o644)
				return err
			},
		)
		testutil.FailErr(t, "apply perm", os.Chmod(filepath.Join(project, "a.txt"), 0o755))
		plan, err := fx.coord.ResolveStackedPromotionPlan(t.Context(), recovery.StackedPromotionRequest{
			ChildCheckpointID: "child", TargetRoots: map[string]string{"primary": project}, Promoter: promoter,
		})
		testutil.FailErr(t, "plan landed", err)
		if !slices.Equal(plan.LandedAncestors, []string{"parent"}) {
			t.Fatalf("landed = %v, want [parent]", plan.LandedAncestors)
		}
		testutil.FailErr(t, "revert perm", os.Chmod(filepath.Join(project, "a.txt"), 0o644))
		plan, err = fx.coord.ResolveStackedPromotionPlan(t.Context(), recovery.StackedPromotionRequest{
			ChildCheckpointID: "child", TargetRoots: map[string]string{"primary": project}, Promoter: promoter,
		})
		testutil.FailErr(t, "plan reverted perm", err)
		if len(plan.LandedAncestors) != 0 {
			t.Fatalf("reverted perm landed = %v, want empty", plan.LandedAncestors)
		}
	})

	t.Run("back_at_base_by_link_text", func(t *testing.T) {
		fx, project, promoter := setupStackedAncestorEvidenceFixture(t,
			func(project string) {
				testutil.FailErr(t, "seed link", os.Symlink("old-target", filepath.Join(project, "l")))
			},
			func(c *layeredfs.Core) error {
				if err := c.Unlink(layeredfs.QualifiedPath{RootID: "primary", Rel: "l"}, false); err != nil {
					return err
				}
				_, err := c.Symlink("new-target", layeredfs.QualifiedPath{RootID: "primary", Rel: "l"})
				return err
			},
			func(c *layeredfs.Core) error {
				_, err := c.WriteFile(layeredfs.QualifiedPath{RootID: "primary", Rel: "b.txt"}, []byte("child\n"), 0o644)
				return err
			},
		)
		testutil.FailErr(t, "rm link", os.Remove(filepath.Join(project, "l")))
		testutil.FailErr(t, "new link", os.Symlink("new-target", filepath.Join(project, "l")))
		plan, err := fx.coord.ResolveStackedPromotionPlan(t.Context(), recovery.StackedPromotionRequest{
			ChildCheckpointID: "child", TargetRoots: map[string]string{"primary": project}, Promoter: promoter,
		})
		testutil.FailErr(t, "plan link landed", err)
		if !slices.Equal(plan.LandedAncestors, []string{"parent"}) {
			t.Fatalf("link landed = %v, want [parent]", plan.LandedAncestors)
		}
		testutil.FailErr(t, "rm link", os.Remove(filepath.Join(project, "l")))
		testutil.FailErr(t, "revert link", os.Symlink("old-target", filepath.Join(project, "l")))
		plan, err = fx.coord.ResolveStackedPromotionPlan(t.Context(), recovery.StackedPromotionRequest{
			ChildCheckpointID: "child", TargetRoots: map[string]string{"primary": project}, Promoter: promoter,
		})
		testutil.FailErr(t, "plan link reverted", err)
		if len(plan.LandedAncestors) != 0 {
			t.Fatalf("reverted link landed = %v, want empty", plan.LandedAncestors)
		}
	})
}

func runStackedAncestorEvidenceLinkAndDetachCases(t *testing.T) {
	t.Helper()
	t.Run("link_above_entry_never_followed", func(t *testing.T) {
		outside := t.TempDir()
		testutil.FailErr(t, "seed outside", os.WriteFile(filepath.Join(outside, "a.txt"), []byte("base\n"), 0o644))
		fx, project, promoter := setupStackedAncestorEvidenceFixture(t,
			func(project string) {
				testutil.FailErr(t, "mkdir sub", os.MkdirAll(filepath.Join(project, "sub"), 0o755))
				testutil.FailErr(t, "seed", os.WriteFile(filepath.Join(project, "sub", "a.txt"), []byte("base\n"), 0o644))
			},
			func(c *layeredfs.Core) error {
				_, err := c.WriteFile(layeredfs.QualifiedPath{RootID: "primary", Rel: "sub/a.txt"}, []byte("parent\n"), 0o644)
				return err
			},
			func(c *layeredfs.Core) error {
				_, err := c.WriteFile(layeredfs.QualifiedPath{RootID: "primary", Rel: "b.txt"}, []byte("child\n"), 0o644)
				return err
			},
		)
		// Replace sub with a symlink pointing to outside/ where a.txt has "base\n": must NOT follow link!
		testutil.FailErr(t, "rm sub", os.RemoveAll(filepath.Join(project, "sub")))
		testutil.FailErr(t, "link sub", os.Symlink(outside, filepath.Join(project, "sub")))
		plan, err := fx.coord.ResolveStackedPromotionPlan(t.Context(), recovery.StackedPromotionRequest{
			ChildCheckpointID: "child", TargetRoots: map[string]string{"primary": project}, Promoter: promoter,
		})
		testutil.FailErr(t, "plan with link above", err)
		if !slices.Equal(plan.LandedAncestors, []string{"parent"}) {
			t.Fatalf("link above entry followed link: landed = %v, want [parent]", plan.LandedAncestors)
		}
	})

	t.Run("detached_folder_ignored_without_error", func(t *testing.T) {
		fx := newRecoveryFixture(t)
		primaryDir := t.TempDir()
		extraDir := t.TempDir()
		testutil.FailErr(t, "seed extra", os.WriteFile(filepath.Join(extraDir, "x.txt"), []byte("base\n"), 0o644))
		roots := []layeredfs.RootSpec{
			{ID: "primary", Label: "primary", TrunkPath: primaryDir, IsPrimary: true},
			{ID: "extra", Label: "extra", TrunkPath: extraDir},
		}
		publish := func(id string, parents []string, work func(*layeredfs.Core) error) {
			core, err := layeredfs.New(layeredfs.Config{ViewID: id, BackingDir: t.TempDir(), Roots: roots})
			testutil.FailErr(t, "new core "+id, err)
			defer func() { _ = core.ReleaseView() }()
			testutil.FailErr(t, "work "+id, work(core))
			publisher, err := checkpoint.NewPublisher(checkpoint.PublisherConfig{
				Core: core, Store: fx.cpStore, WorkerID: "worker-" + id, TaskID: "task", ProjectID: "project", SourceGeneration: "gen",
				SelectedRoots: roots, ParentCheckpoints: parents,
			})
			testutil.FailErr(t, "publisher "+id, err)
			_, err = publisher.Publish(t.Context(), checkpoint.PublishRequest{CheckpointID: id})
			testutil.FailErr(t, "publish "+id, err)
		}
		publish("parent", nil, func(c *layeredfs.Core) error {
			_, err := c.WriteFile(layeredfs.QualifiedPath{RootID: "extra", Rel: "x.txt"}, []byte("parent\n"), 0o644)
			return err
		})
		publish("child", []string{"parent"}, func(c *layeredfs.Core) error {
			_, err := c.WriteFile(layeredfs.QualifiedPath{RootID: "primary", Rel: "b.txt"}, []byte("child\n"), 0o644)
			return err
		})
		// Only primary is still attached; extra is detached.
		promoter, err := checkpoint.NewPromoter(checkpoint.PromoterConfig{Store: fx.cpStore, TargetRoots: map[string]string{"primary": primaryDir}, PrimaryRoot: "primary"})
		testutil.FailErr(t, "promoter", err)
		plan, err := fx.coord.ResolveStackedPromotionPlan(t.Context(), recovery.StackedPromotionRequest{
			ChildCheckpointID: "child", TargetRoots: map[string]string{"primary": primaryDir}, Promoter: promoter,
		})
		testutil.FailErr(t, "plan with detached folder", err)
		if !slices.Equal(plan.LandedAncestors, []string{"parent"}) {
			t.Fatalf("detached folder landed = %v, want [parent]", plan.LandedAncestors)
		}
	})

	// A path the landing left out says nothing about it; one it wrote and that is
	// back at its base was undone.
	t.Run("paths left out of a landing", func(t *testing.T) {
		qpA := layeredfs.QualifiedPath{RootID: "primary", Rel: "a.txt"}
		for name, tc := range map[string]struct{ dropped, wantLanded []string }{
			"left out": {[]string{qpA.Rel}, []string{"parent"}},
			"undone":   {nil, nil},
		} {
			t.Run(name, func(t *testing.T) {
				var dropped []layeredfs.QualifiedPath
				for _, rel := range tc.dropped {
					dropped = append(dropped, layeredfs.QualifiedPath{RootID: qpA.RootID, Rel: rel})
				}
				fx, project, promoter := setupStackedAncestorEvidenceFixture(t,
					func(project string) {
						testutil.FailErr(t, "seed", os.WriteFile(filepath.Join(project, "a.txt"), []byte("base\n"), 0o644))
					},
					func(c *layeredfs.Core) error {
						_, err := c.WriteFile(qpA, []byte("parent\n"), 0o644)
						return err
					},
					func(c *layeredfs.Core) error {
						_, err := c.WriteFile(layeredfs.QualifiedPath{RootID: "primary", Rel: "b.txt"}, []byte("child\n"), 0o644)
						return err
					},
				)
				promDir := filepath.Join(fx.cpStore.RootDir(), "promotions")
				testutil.FailErr(t, "mkdir promotions", os.MkdirAll(promDir, 0o700))
				promRaw, err := json.Marshal(checkpoint.PromotionJournalRecord{
					TransactionID:       "tx-parent",
					CheckpointID:        "parent",
					State:               checkpoint.PromotionStateApplied,
					FilePromotionStatus: checkpoint.EffectCompleted,
					RefImportStatus:     checkpoint.EffectSkipped,
					DroppedPaths:        dropped,
				})
				testutil.FailErr(t, "marshal promotion record", err)
				testutil.FailErr(t, "write applied promotion record", os.WriteFile(filepath.Join(promDir, "tx-parent.json"), promRaw, 0o600))
				plan, err := fx.coord.ResolveStackedPromotionPlan(t.Context(), recovery.StackedPromotionRequest{
					ChildCheckpointID: "child", TargetRoots: map[string]string{"primary": project}, Promoter: promoter,
				})
				testutil.FailErr(t, "ResolveStackedPromotionPlan", err)
				if !slices.Equal(plan.LandedAncestors, tc.wantLanded) {
					t.Fatalf("LandedAncestors = %v, want %v", plan.LandedAncestors, tc.wantLanded)
				}
			})
		}
	})
}

func stackedPublisher(t *testing.T, fx *recoveryFixture, project string) func(string, []string, func(*layeredfs.Core) error) {
	root := layeredfs.RootSpec{ID: "primary", Label: "primary", TrunkPath: project, IsPrimary: true}
	return func(id string, parents []string, work func(*layeredfs.Core) error) {
		core, err := layeredfs.New(layeredfs.Config{ViewID: id, BackingDir: t.TempDir(), Roots: []layeredfs.RootSpec{root}})
		testutil.FailErr(t, "new core "+id, err)
		defer func() { _ = core.ReleaseView() }()
		testutil.FailErr(t, "work "+id, work(core))
		publisher, err := checkpoint.NewPublisher(checkpoint.PublisherConfig{
			Core: core, Store: fx.cpStore, WorkerID: "worker-" + id, TaskID: "task", ProjectID: "project", SourceGeneration: "gen",
			SelectedRoots: []layeredfs.RootSpec{root}, ParentCheckpoints: parents,
		})
		testutil.FailErr(t, "publisher "+id, err)
		_, err = publisher.Publish(t.Context(), checkpoint.PublishRequest{CheckpointID: id})
		testutil.FailErr(t, "publish "+id, err)
	}
}

func TestFoldedParentDoesNotReofferDroppedEdits(t *testing.T) {
	for _, parent := range []string{"parent", "child"} {
		t.Run(parent, func(t *testing.T) {
			edit := func(path string) func(*layeredfs.Core) error {
				return func(c *layeredfs.Core) error {
					_, err := c.WriteFile(layeredfs.QualifiedPath{RootID: "primary", Rel: path}, []byte("worker\n"), 0o644)
					return err
				}
			}
			fx, project, promoter := setupStackedAncestorEvidenceFixture(t, func(project string) {
				testutil.FailErr(t, "seed", os.WriteFile(filepath.Join(project, "a"), []byte("base\n"), 0o644))
			}, edit("a"), edit("b"))
			stackedPublisher(t, fx, project)("next", []string{parent}, edit("c"))
			target := filepath.Join(project, "a")
			testutil.FailErr(t, "conflict", os.WriteFile(target, []byte("local\n"), 0o644))
			a := layeredfs.QualifiedPath{RootID: "primary", Rel: "a"}
			roots := map[string]string{"primary": project}
			req := recovery.StackedPromotionRequest{
				ChildCheckpointID: "child", TargetRoots: roots, Promoter: promoter, Unlanded: []string{"parent"},
				Resolutions: map[layeredfs.QualifiedPath]checkpoint.ConflictResolution{a: {Choice: checkpoint.ResolutionKeepTarget}},
			}
			tx, err := checkpoint.BeginTransaction(checkpoint.TransactionConfig{Dir: filepath.Join(t.TempDir(), "tx"), ID: "first"})
			testutil.FailErr(t, "begin", err)
			req.Transaction = tx
			_, err = fx.coord.PromoteStackedCheckpoint(t.Context(), req)
			testutil.FailErr(t, "apply before rollback", err)
			testutil.FailErr(t, "rollback", tx.Rollback(t.Context()))
			if _, err := os.Stat(filepath.Join(project, "b")); !os.IsNotExist(err) {
				t.Fatalf("child survived rollback: %v", err)
			}
			_, err = fx.coord.ResolveStackedPromotionPlan(t.Context(), recovery.StackedPromotionRequest{
				ChildCheckpointID: "next", TargetRoots: roots, Promoter: promoter,
			})
			testutil.FailErr(t, "resolve without a dangling reference", err)
			testutil.FailErr(t, "keep target and land child", promoteStackedAndCommit(t, fx.coord, req))
			if got, err := os.ReadFile(target); err != nil || string(got) != "local\n" {
				t.Fatalf("kept target = %q, %v", got, err)
			}
			testutil.FailErr(t, "restore base", os.WriteFile(target, []byte("base\n"), 0o644))
			testutil.FailErr(t, "land next", promoteStackedAndCommit(t, fx.coord, recovery.StackedPromotionRequest{
				ChildCheckpointID: "next", TargetRoots: roots, Promoter: promoter,
			}))
			for path, want := range map[string]string{"a": "base\n", "b": "worker\n", "c": "worker\n"} {
				if got, err := os.ReadFile(filepath.Join(project, path)); err != nil || string(got) != want {
					t.Errorf("%s = %q, %v, want %q", path, got, err, want)
				}
			}
		})
	}
}
