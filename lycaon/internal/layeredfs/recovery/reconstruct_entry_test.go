package recovery_test

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/testutil"
)

// rebuiltView is what one way of writing a recorded checkpoint into a new view left behind.
type rebuiltView struct {
	core *layeredfs.Core
	tree string
	// copied is set for a copied tree, whose later work is saved by reading it again on top of parents.
	copied  *adapter.PreparedView
	parents []string
}

// Every case records a real worker's checkpoint, optionally changes the project afterwards, and
// rebuilds it by each path the app uses. {target} is a folder a link leads to: once inside the
// project, once outside it. Neither may change.
func TestRecordedCheckpointRebuildsTheSameInEveryView(t *testing.T) {
	primary := func(rel string) layeredfs.QualifiedPath {
		return layeredfs.QualifiedPath{RootID: "primary", Rel: rel}
	}
	write := func(t *testing.T, core *layeredfs.Core, rel, body string) {
		t.Helper()
		_, err := core.WriteFile(primary(rel), []byte(body), 0o644)
		testutil.FailErr(t, "worker writes "+rel, err)
	}
	remove := func(t *testing.T, core *layeredfs.Core, rel string, folder bool) {
		t.Helper()
		testutil.FailErr(t, "worker removes "+rel, core.Unlink(primary(rel), folder))
	}
	mkdir := func(t *testing.T, core *layeredfs.Core, rel string) {
		t.Helper()
		_, err := core.Mkdir(primary(rel), 0o755)
		testutil.FailErr(t, "worker makes folder "+rel, err)
	}
	chmod := func(t *testing.T, core *layeredfs.Core, rel string, mode fs.FileMode) {
		t.Helper()
		_, err := core.SetAttr(primary(rel), layeredfs.SetAttrRequest{Mode: &mode})
		testutil.FailErr(t, "worker changes mode of "+rel, err)
	}
	folderWithFiles := func(t *testing.T, trunk, _ string) {
		writeFile(t, filepath.Join(trunk, "dir", "old.txt"), "old\n")
		writeFile(t, filepath.Join(trunk, "dir", "stay.txt"), "stay\n")
	}
	folderBecomesLink := func(t *testing.T, trunk, target string) {
		testutil.FailErr(t, "remove project folder", os.RemoveAll(filepath.Join(trunk, "dir")))
		testutil.FailErr(t, "link in project", os.Symlink(target, filepath.Join(trunk, "dir")))
	}
	folderToLink := func(t *testing.T, core *layeredfs.Core, target string) {
		remove(t, core, "dir/old.txt", false)
		remove(t, core, "dir/stay.txt", false)
		remove(t, core, "dir", true)
		_, err := core.Symlink(target, primary("dir"))
		testutil.FailErr(t, "worker links dir", err)
	}

	note := func(t *testing.T, core *layeredfs.Core, rel string) {
		t.Helper()
		testutil.FailErr(t, "worker sets attribute on "+rel, core.SetXattr(primary(rel), "user.note", []byte("noted"), true))
	}

	noteInProject := func(t *testing.T, path string) {
		t.Helper()
		testutil.FailErr(t, "set attribute on "+path, unix.Lsetxattr(path, "user.note", []byte("noted"), 0))
	}

	cases := []struct {
		name    string
		project func(t *testing.T, trunk, target string)
		work    func(t *testing.T, core *layeredfs.Core, target string)
		later   func(t *testing.T, trunk, target string)
		want    map[string]string
		refuses string
		// next is the worker's later work in a copied tree, and wantNext what it leaves.
		next     func(t *testing.T, tree string)
		wantNext map[string]string
	}{
		{
			name: "link replaced by folder",
			project: func(t *testing.T, trunk, target string) {
				testutil.FailErr(t, "link in project", os.Symlink(target, filepath.Join(trunk, "dir")))
			},
			work: func(t *testing.T, core *layeredfs.Core, _ string) {
				remove(t, core, "dir", false)
				mkdir(t, core, "dir")
				write(t, core, "dir/new.txt", "new\n")
			},
			want: map[string]string{"dir": "folder 0755", "dir/old.txt": "absent", "dir/new.txt": "file 0644 new\n"},
		},
		{
			name:    "folder remade while the project made it a link",
			project: folderWithFiles,
			work: func(t *testing.T, core *layeredfs.Core, _ string) {
				remove(t, core, "dir/old.txt", false)
				remove(t, core, "dir/stay.txt", false)
				remove(t, core, "dir", true)
				mkdir(t, core, "dir")
				write(t, core, "dir/new.txt", "new\n")
			},
			later: folderBecomesLink,
			want:  map[string]string{"dir": "folder 0755", "dir/old.txt": "absent", "dir/new.txt": "file 0644 new\n"},
		},
		{
			name: "folder replaced by link", project: folderWithFiles, work: folderToLink,
			want: map[string]string{"dir": "link {target}"},
		},
		{
			name: "folder replaced by the link the project now has", project: folderWithFiles, work: folderToLink, later: folderBecomesLink,
			want: map[string]string{"dir": "link {target}"},
		},
		{
			name:    "deletion below a link only the project made",
			project: folderWithFiles,
			work:    func(t *testing.T, core *layeredfs.Core, _ string) { remove(t, core, "dir/old.txt", false) },
			later:   folderBecomesLink,
			refuses: "dir",
		},
		{
			name:    "edit below a link only the project made",
			project: folderWithFiles,
			work:    func(t *testing.T, core *layeredfs.Core, _ string) { write(t, core, "dir/old.txt", "edited\n") },
			later:   folderBecomesLink,
			refuses: "dir",
		},
		{
			name: "new file where the project now has a folder",
			work: func(t *testing.T, core *layeredfs.Core, _ string) { write(t, core, "name", "file\n") },
			later: func(t *testing.T, trunk, _ string) {
				writeFile(t, filepath.Join(trunk, "name", "inner.txt"), "inner\n")
			},
			want: map[string]string{"name": "file 0644 file\n", "name/inner.txt": "absent"},
			next: func(t *testing.T, tree string) {
				testutil.FailErr(t, "remove file", os.Remove(filepath.Join(tree, "name")))
				writeFile(t, filepath.Join(tree, "name", "inner.txt"), "inner\n")
			},
			wantNext: map[string]string{"name": "folder 0755", "name/inner.txt": "file 0644 inner\n"},
		},
		{
			name: "changed modes",
			project: func(t *testing.T, trunk, target string) {
				folderWithFiles(t, trunk, target)
				writeFile(t, filepath.Join(trunk, "run.sh"), "run\n")
			},
			work: func(t *testing.T, core *layeredfs.Core, _ string) {
				write(t, core, "dir/new.txt", "new\n")
				chmod(t, core, "dir", 0o500)
				chmod(t, core, "run.sh", 0o775)
			},
			want: map[string]string{
				"dir": "folder 0500", "dir/new.txt": "file 0644 new\n", "dir/stay.txt": "file 0644 stay\n", "run.sh": "file 0775 run\n",
			},
		},
		{
			name: "folder replaced by file", project: folderWithFiles,
			work: func(t *testing.T, core *layeredfs.Core, _ string) {
				remove(t, core, "dir/old.txt", false)
				remove(t, core, "dir/stay.txt", false)
				remove(t, core, "dir", true)
				write(t, core, "dir", "file\n")
			},
			want: map[string]string{"dir": "file 0644 file\n", "dir/old.txt": "absent"},
			next: func(t *testing.T, tree string) {
				testutil.FailErr(t, "remove file", os.Remove(filepath.Join(tree, "dir")))
				writeFile(t, filepath.Join(tree, "dir", "old.txt"), "old\n")
			},
			wantNext: map[string]string{"dir": "folder 0755", "dir/old.txt": "file 0644 old\n", "dir/stay.txt": "absent"},
		},
		{
			name: "work inside folders the project keeps read-only",
			project: func(t *testing.T, trunk, target string) {
				folderWithFiles(t, trunk, target)
				writeFile(t, filepath.Join(trunk, "gone", "a.txt"), "a\n")
				for _, dir := range []string{"dir", "gone"} {
					path := filepath.Join(trunk, dir)
					testutil.FailErr(t, "make project folder read-only", os.Chmod(path, 0o500))
					t.Cleanup(func() { _ = os.Chmod(path, 0o700) })
				}
			},
			work: func(t *testing.T, core *layeredfs.Core, _ string) {
				chmod(t, core, "dir", 0o755)
				remove(t, core, "dir/old.txt", false)
				write(t, core, "dir/new.txt", "new\n")
				chmod(t, core, "dir", 0o500)
				chmod(t, core, "gone", 0o755)
				remove(t, core, "gone/a.txt", false)
				remove(t, core, "gone", true)
			},
			want: map[string]string{
				"dir": "folder 0500", "dir/old.txt": "absent", "dir/new.txt": "file 0644 new\n", "dir/stay.txt": "file 0644 stay\n", "gone": "absent",
			},
		},
		{
			name: "extended attributes", project: folderWithFiles,
			work: func(t *testing.T, core *layeredfs.Core, _ string) {
				write(t, core, "dir/new.txt", "new\n")
				for _, rel := range []string{"dir", "dir/old.txt", "dir/new.txt"} {
					note(t, core, rel)
				}
				chmod(t, core, "dir/new.txt", 0o444)
				chmod(t, core, "dir", 0o500)
			},
			want: map[string]string{
				"dir": "folder 0500 (noted)", "dir/old.txt": "file 0644 (noted) old\n", "dir/new.txt": "file 0444 (noted) new\n",
			},
		},
		{
			name: "removed attributes",
			project: func(t *testing.T, trunk, target string) {
				folderWithFiles(t, trunk, target)
				for _, rel := range []string{"dir", "dir/old.txt", "dir/stay.txt"} {
					noteInProject(t, filepath.Join(trunk, filepath.FromSlash(rel)))
				}
			},
			work: func(t *testing.T, core *layeredfs.Core, _ string) {
				for _, rel := range []string{"dir", "dir/old.txt"} {
					testutil.FailErr(t, "worker removes attribute from "+rel, core.RemoveXattr(primary(rel), "user.note", true))
				}
			},
			want: map[string]string{"dir": "folder 0755", "dir/old.txt": "file 0644 old\n", "dir/stay.txt": "file 0644 (noted) stay\n"},
		},
		{
			name: "modes that shut everyone out",
			project: func(t *testing.T, trunk, target string) {
				folderWithFiles(t, trunk, target)
				writeFile(t, filepath.Join(trunk, "closed", "a.txt"), "a\n")
			},
			work: func(t *testing.T, core *layeredfs.Core, _ string) {
				chmod(t, core, "dir/old.txt", 0)
				write(t, core, "closed/a.txt", "edited\n")
				chmod(t, core, "closed", 0)
			},
			want: map[string]string{"dir/old.txt": "file 0000 old\n", "closed": "folder 0000"},
		},
	}
	for _, tc := range cases {
		for _, place := range []string{"inside", "outside"} {
			t.Run(tc.name+"/"+place, func(t *testing.T) {
				fx := newRecoveryFixture(t)
				writeFile(t, filepath.Join(fx.trunkDir, "kept", "old.txt"), "kept\n")
				target := "kept"
				targetFile := filepath.Join(fx.trunkDir, "kept", "old.txt")
				if place == "outside" {
					target = t.TempDir()
					targetFile = filepath.Join(target, "old.txt")
					writeFile(t, targetFile, "kept\n")
				}
				if tc.project != nil {
					tc.project(t, fx.trunkDir, target)
				}
				manifest := recordWork(t, fx, func(core *layeredfs.Core) { tc.work(t, core, target) })
				if tc.later != nil {
					tc.later(t, fx.trunkDir, target)
				}
				for name, rebuild := range fx.rebuilds(manifest) {
					t.Run(name, func(t *testing.T) {
						got, err := rebuild(t)
						if body, readErr := os.ReadFile(targetFile); readErr != nil || string(body) != "kept\n" {
							t.Errorf("rebuild changed the link's target: %q, %v", body, readErr)
						}
						if tc.refuses != "" {
							if err == nil || !strings.Contains(err.Error(), tc.refuses+" is a symlink") && !strings.Contains(err.Error(), "parent dir "+tc.refuses+":") {
								t.Fatalf("rebuild = %v, want a refusal naming %s", err, tc.refuses)
							}
							got.expect(t, "kept/old.txt", "file 0644 kept\n")
							return
						}
						testutil.FailErr(t, "rebuild", err)
						got.expect(t, "kept/old.txt", "file 0644 kept\n")
						for rel, want := range tc.want {
							got.expect(t, rel, strings.ReplaceAll(want, "{target}", target))
						}
						if got.copied == nil {
							return
						}
						id := strings.ReplaceAll(name, " ", "-")
						saved := got.expectSaved(t, fx, id, tc.want, target)
						if len(got.parents) > 0 && len(saved.Entries) > 0 {
							t.Errorf("a stacked copy nobody worked in saved %+v", saved.Entries)
						}
						if tc.next != nil {
							tc.next(t, got.tree)
							got.expectSaved(t, fx, id+"-next", tc.wantNext, target)
						}
						if body, err := os.ReadFile(targetFile); err != nil || string(body) != "kept\n" {
							t.Errorf("saving changed the link's target: %q, %v", body, err)
						}
					})
				}
			})
		}
	}
}

// recordWork publishes what a worker did in a view of the project and reads it back from the store.
func recordWork(t *testing.T, fx *recoveryFixture, work func(*layeredfs.Core)) checkpoint.Manifest {
	t.Helper()
	view, err := fx.mountedAdp.Prepare(t.Context(), fx.prepareRequest("view-recorded"))
	testutil.FailErr(t, "prepare worker view", err)
	defer func() { _, _ = fx.mountedAdp.Release(context.Background(), view.ViewID) }()
	work(view.Core)
	return publishView(t, fx, "cp-recorded", checkpoint.PublisherConfig{Core: view.Core})
}

func publishView(t *testing.T, fx *recoveryFixture, id string, cfg checkpoint.PublisherConfig) checkpoint.Manifest {
	t.Helper()
	cfg.Store, cfg.WorkerID, cfg.TaskID, cfg.ProjectID, cfg.SourceGeneration = fx.cpStore, "worker-recorded", "task", "project", "1"
	cfg.SelectedRoots = []layeredfs.RootSpec{{ID: "primary", Label: "primary", TrunkPath: fx.trunkDir, IsPrimary: true}}
	publisher, err := checkpoint.NewPublisher(cfg)
	testutil.FailErr(t, "new publisher", err)
	_, err = publisher.Publish(t.Context(), checkpoint.PublishRequest{CheckpointID: id})
	testutil.FailErr(t, "publish "+id, err)
	manifest, err := fx.cpStore.LoadManifest(id)
	testutil.FailErr(t, "load manifest "+id, err)
	return manifest
}

// prepareView builds a new view and releases it with the test.
func (fx *recoveryFixture) prepareView(t *testing.T, adp adapter.Adapter, viewID string, parents []layeredfs.ParentLayer) (*adapter.PreparedView, error) {
	t.Helper()
	req := fx.prepareRequest(viewID)
	req.WorkerID, req.ParentLayers = viewID, parents
	view, err := adp.Prepare(t.Context(), req)
	if err == nil {
		t.Cleanup(func() { _, _ = adp.Release(context.Background(), viewID) })
	}
	return view, err
}

func (fx *recoveryFixture) stackedCopy(t *testing.T, viewID, checkpointID string) (rebuiltView, error) {
	t.Helper()
	layers, _, err := fx.coord.OpenCheckpointChainLayers(t.Context(), []string{checkpointID})
	testutil.FailErr(t, "open parent", err)
	view, err := fx.prepareView(t, adapter.NewEagerCopyAdapter(), viewID, layers)
	if err != nil {
		return rebuiltView{}, err
	}
	return rebuiltView{tree: view.PrimaryWorkPath, copied: view, parents: []string{checkpointID}}, nil
}

func (fx *recoveryFixture) rebuilds(manifest checkpoint.Manifest) map[string]func(*testing.T) (rebuiltView, error) {
	return map[string]func(*testing.T) (rebuiltView, error){
		"recovered mounted view": func(t *testing.T) (rebuiltView, error) {
			view, err := fx.prepareView(t, fx.mountedAdp, "view-mounted", nil)
			testutil.FailErr(t, "prepare", err)
			return rebuiltView{core: view.Core}, fx.coord.ApplyCheckpointToView(t.Context(), view, manifest)
		},
		"recovered copied view": func(t *testing.T) (rebuiltView, error) {
			view, err := fx.prepareView(t, adapter.NewEagerCopyAdapter(), "view-copied", nil)
			testutil.FailErr(t, "prepare", err)
			return rebuiltView{core: view.Core, tree: view.PrimaryWorkPath, copied: view}, fx.coord.ApplyCheckpointToView(t.Context(), view, manifest)
		},
		"stacked copied view": func(t *testing.T) (rebuiltView, error) {
			return fx.stackedCopy(t, "view-stacked", manifest.CheckpointID)
		},
	}
}

func (v rebuiltView) expect(t *testing.T, rel, want string) {
	t.Helper()
	if v.core != nil {
		if got := coreEntry(t, v.core, rel); got != want {
			t.Errorf("view has %s = %q, want %q", rel, got, want)
		}
	}
	if v.tree != "" {
		if got := diskEntry(t, filepath.Join(v.tree, filepath.FromSlash(rel))); got != want {
			t.Errorf("copied tree has %s = %q, want %q", rel, got, want)
		}
	}
}

// expectSaved saves the copied tree the way a checkpoint does and builds another copy from the
// result. The view and the new copy must have what the worker had. It returns what was saved.
func (v rebuiltView) expectSaved(t *testing.T, fx *recoveryFixture, id string, want map[string]string, target string) checkpoint.Manifest {
	t.Helper()
	adp := adapter.NewEagerCopyAdapter()
	_, _, err := adp.ChangedPaths(t.Context(), v.copied.ViewID)
	testutil.FailErr(t, "list changes of the rebuilt copy", err)
	saved := publishView(t, fx, "cp-"+id, checkpoint.PublisherConfig{
		Core: v.copied.Core, ParentCheckpoints: v.parents,
		Callbacks: checkpoint.BarrierCallbacks{AcquireAdapterBarrier: func(ctx context.Context) (layeredfs.BarrierToken, func() error, error) {
			receipt, release, err := adp.CheckpointBarrier(ctx, v.copied.ViewID)
			return receipt.Token, release, err
		}},
	})
	next, err := fx.stackedCopy(t, "view-"+id, saved.CheckpointID)
	testutil.FailErr(t, "build a copy from the saved work", err)
	for rel, entry := range want {
		entry = strings.ReplaceAll(entry, "{target}", target)
		rebuiltView{core: v.copied.Core, tree: v.tree}.expect(t, rel, entry)
		next.expect(t, rel, entry)
	}
	return saved
}

func coreEntry(t *testing.T, core *layeredfs.Core, rel string) string {
	t.Helper()
	qp := layeredfs.QualifiedPath{RootID: "primary", Rel: rel}
	attr, err := core.Lstat(qp)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return "absent"
	}
	testutil.FailErr(t, "stat "+rel, err)
	noted := ""
	if value, err := core.GetXattr(qp, "user.note", true); err == nil {
		noted = " (" + string(value) + ")"
	}
	switch attr.Kind {
	case layeredfs.EntryDirectory:
		return fmt.Sprintf("folder %04o%s", attr.Mode.Perm(), noted)
	case layeredfs.EntrySymlink:
		return "link " + attr.LinkTarget
	default:
		body, err := core.ReadFile(qp)
		testutil.FailErr(t, "read "+rel, err)
		return fmt.Sprintf("file %04o%s %s", attr.Mode.Perm(), noted, body)
	}
}

func diskEntry(t *testing.T, path string) string {
	t.Helper()
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return "absent"
	}
	testutil.FailErr(t, "stat "+path, err)
	if info.Mode().Perm()&0o400 == 0 {
		testutil.FailErr(t, "open "+path+" for the test", os.Chmod(path, 0o700))
		defer func() { _ = os.Chmod(path, info.Mode().Perm()) }()
	}
	attributes, err := layeredfs.LowerXattrs(filepath.Dir(path), filepath.Base(path))
	testutil.FailErr(t, "read attributes of "+path, err)
	noted := ""
	if value, ok := attributes["user.note"]; ok {
		noted = " (" + string(value) + ")"
	}
	switch {
	case info.IsDir():
		return fmt.Sprintf("folder %04o%s", info.Mode().Perm(), noted)
	case info.Mode()&fs.ModeSymlink != 0:
		target, err := os.Readlink(path)
		testutil.FailErr(t, "read link "+path, err)
		return "link " + target
	default:
		body, err := os.ReadFile(path)
		testutil.FailErr(t, "read "+path, err)
		return fmt.Sprintf("file %04o%s %s", info.Mode().Perm(), noted, body)
	}
}
