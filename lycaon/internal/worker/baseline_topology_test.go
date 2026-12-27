package worker

import (
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/eventoutbox"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/sourceblob"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerlane"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
	"github.com/lycaon/lycaon/pkg/api"
	"golang.org/x/sys/unix"
)

func TestCompletionRetainsBranchUntilBaselineTopologyCanBeLoaded(t *testing.T) {
	ctx := t.Context()
	database := testdbfixture.Open(t, "store.db")
	primary := t.TempDir()
	testdbseed.InsertSessionWithRoot(t, database, "parent", testdbseed.DefaultProjectID, primary)
	queue := NewSQLServices(database, 1).Queue
	data := testbaseline.DataDir(t, database)
	queue.Branches.SetBaselineStore(workspacebaseline.New(database, sourceblob.New(filepath.Join(data, "source-content")), filepath.Join(data, "worker-baselines")))
	queue.SetEventOutbox(eventoutbox.New(database, nil))
	id, err := queue.Enqueue(ctx, api.WorkerTask{ID: "topology", ParentSessionID: "parent", ProjectID: testdbseed.DefaultProjectID, AgentType: "implementer", Prompt: "work", Brief: "work", WorkspacePath: primary, Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite}})
	testutil.FailErr(t, "enqueue", err)
	task, err := queue.ClaimNext(ctx, ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "poller"})
	testutil.FailErr(t, "claim", err)
	if task == nil {
		t.Fatal("worker not claimed")
	}
	branch := filepath.Join(testbaseline.DataDir(t, database), "worker-branches", id)
	testutil.FailErr(t, "create branch", os.MkdirAll(branch, 0o700))
	baseline := testbaseline.Durable(t, "root", database, id, branch)
	testutil.FailErr(t, "write change", os.WriteFile(filepath.Join(branch, "changed.txt"), []byte("retained"), 0o600))
	bound, err := queue.store.SetWorkerWorkspace(ctx, id, branch, baseline)
	testutil.FailErr(t, "bind branch", err)
	if !bound {
		t.Fatal("branch not bound")
	}
	task = readBoundWorker(t, queue.reads, id)
	if committed, err := queue.Complete(ctx, task, api.WorkerResult{Summary: "done"}); err == nil || committed {
		t.Fatalf("missing topology completion = %v, %v", committed, err)
	}
	persisted, ok := queue.reads.Get(id)
	if !ok || persisted.Status != api.WorkerStatusRunning || persisted.WorkspaceOverlayPath != "" {
		t.Fatalf("failed completion changed job: %+v", persisted)
	}
	body, err := os.ReadFile(filepath.Join(branch, "changed.txt"))
	testutil.FailErr(t, "read retained branch", err)
	if string(body) != "retained" {
		t.Fatalf("retained body = %q", body)
	}
	testbaseline.RecordBranch(t, "root", primary, branch)
	committed, err := queue.Complete(ctx, task, api.WorkerResult{Summary: "done"})
	testutil.FailErr(t, "retry completion", err)
	if !committed {
		t.Fatal("retry did not commit")
	}
	persisted, ok = queue.reads.Get(id)
	if !ok || persisted.WorkspaceOverlayPath == "" {
		t.Fatalf("retry did not seal overlay: %+v", persisted)
	}
	reader, err := workspacebaseline.Open(ctx, persisted.WorkspaceOverlayPath, workspacebaseline.ContentStore(persisted.WorkspaceOverlayPath))
	testutil.FailErr(t, "open sealed overlay", err)
	defer func() { _ = reader.Close() }()
	if _, exists, err := reader.LookupIdentity(ctx, nil, "root", "changed.txt"); err != nil || !exists {
		t.Fatalf("sealed identity = %v, %v", exists, err)
	}
}

func TestSealedRoundCanLandAfterAnUnchangedRoundOnTheSameBranch(t *testing.T) {
	ctx := t.Context()
	f := newLayeredWorkerFixture(t, nil)
	testdbseed.InsertSession(t, f.db, "coord", testdbseed.DefaultProjectID)
	records := workerrecords.New(f.db)
	actor := workerrecords.Actor{SessionID: "coord", Role: workerrecords.RoleCoordinator, PrincipalID: "coord"}
	w, err := records.CreateWorker(ctx, actor, workerrecords.Op{ID: "create"}, workerrecords.WorkerSpec{
		Name: "editor", AgentType: "implementer", ScopeMode: workerrecords.ScopeWrite,
	})
	testutil.FailErr(t, "create worker", err)
	lanes := &WorkerLanes{Records: records, Lanes: workerlane.New(f.manager, records), State: workerlane.NewM14State(f.queue.reads)}
	f.queue.Branches.SetWorkerLanes(lanes)
	branch := filepath.Join(f.branches, testdbseed.DefaultProjectID, w.WorkerID)
	testutil.FailErr(t, "create branch", os.MkdirAll(branch, 0o700))
	testutil.FailErr(t, "record baseline branch", workspace.WriteJobMeta(enginepaths.MetaDirForBranchRoot(branch), workspace.JobMeta{
		FormatVersion:    workspace.JobMetaFormatV1,
		Roots:            []workspace.JobMetaRoot{{ID: "root-id", Path: f.source, Label: "source", IsPrimary: true}},
		SnapshotComplete: true,
	}))
	for _, name := range []string{"main.go", "gone.go"} {
		data, err := os.ReadFile(filepath.Join(f.source, name))
		testutil.FailErr(t, "read source", err)
		testutil.FailErr(t, "copy source", os.WriteFile(filepath.Join(branch, name), data, 0o644))
	}
	const edit = "package first\n"
	for _, id := range []string{"first", "second"} {
		_, err := f.queue.Enqueue(ctx, api.WorkerTask{
			ID: id, ParentSessionID: "coord", ProjectID: testdbseed.DefaultProjectID, WorkspacePath: f.source,
			WorkspaceRootID: "root-id", Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite},
			AgentType: "implementer", Prompt: "work", Brief: "work",
		})
		testutil.FailErr(t, "enqueue", err)
		_, err = records.AdmitRound(ctx, actor, workerrecords.Op{ID: "admit-" + id}, w.WorkerID, workerrecords.RoundSpec{JobID: id, ExecutionTarget: "local"})
		testutil.FailErr(t, "admit round", err)
		task, err := f.queue.ClaimNext(ctx, ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
		if err != nil || task == nil || task.ID != id {
			t.Fatalf("claim %s = %+v, %v", id, task, err)
		}
		binding := &workspace.Binding{ID: w.WorkerID, Root: branch}
		b := f.queue.Branches
		other := *task
		for _, claim := range []*api.WorkerTask{task, &other} {
			testutil.FailErr(t, "bind baseline", b.bindWorkerBranch(ctx, claim, binding, workspace.SandboxLayout{}, b.baselines, f.manager, false, nil))
			stored, found, err := f.queue.reads.ReadTask(ctx, id)
			testutil.FailErr(t, "read binding", err)
			want := api.WorkerFolders{WorkspaceStateRoot: testbaseline.DataDir(t, f.db), WorkspaceRoot: branch}
			if !found || claim.WorkerFolders != want || stored.WorkerFolders != want || claim.WorkspaceBaselinePath != stored.WorkspaceBaselinePath {
				t.Fatalf("claim %s returned %+v, stored %+v, want %+v", id, claim.WorkerFolders, stored, want)
			}
		}
		if id == "first" {
			testutil.FailErr(t, "write first edit", os.WriteFile(filepath.Join(branch, "main.go"), []byte(edit), 0o644))
		}
		if won, err := f.queue.Complete(ctx, task, api.WorkerResult{Status: "complete"}); !won || err != nil {
			t.Fatalf("complete %s: won=%v err=%v", id, won, err)
		}
		assertFileHolds(t, filepath.Join(branch, "main.go"), edit)
		got, ok, err := f.queue.reads.ReadTask(ctx, id)
		if err != nil || !ok || (got.MergeStatus == api.WorkerMergeStatusPending) != (id == "first") {
			t.Fatalf("round %s = %+v, err=%v", id, got, err)
		}
	}
	svc := newMergeServiceForFixture(t, f)
	svc.Lanes = lanes
	result, err := svc.PromoteOverlay(ctx, "coord", "first", api.PromoteOverlayInput{})
	testutil.FailErr(t, "land earlier result", err)
	if result.Status != api.WorkerMergeStatusMerged {
		t.Fatalf("earlier result = %+v", result)
	}
	assertFileHolds(t, filepath.Join(f.source, "main.go"), edit)
}

func TestWorkerReportMatchesSavedChanges(t *testing.T) {
	const (
		pending = api.WorkerMergeStatusPending
		aborted = api.WorkerMergeStatusAborted
	)
	deleted := workspace.BranchEntry{Path: "main.go", Kind: layeredfs.EntryRegular, Deleted: true}
	edit := workspace.BranchEntry{Path: "main.go", Kind: layeredfs.EntryRegular}
	cases := []struct {
		name   string
		change func(workerFolder)
		merge  api.WorkerMergeStatus
		want   []workspace.BranchEntry
	}{
		{"attribute only", func(w workerFolder) { w.attribute("main.go", false) }, pending, []workspace.BranchEntry{edit}},
		{"attribute with edits", func(w workerFolder) { w.attribute("main.go", false); w.write("next.go") }, pending, []workspace.BranchEntry{edit, {Path: "next.go", Kind: layeredfs.EntryRegular}}},
		{"attribute undone", func(w workerFolder) { w.attribute("main.go", true) }, aborted, nil},
		{"directory touch", func(w workerFolder) { w.touch("before") }, aborted, nil},
		{"directory attribute undone", func(w workerFolder) { w.attribute("before", true) }, aborted, nil},
		{"placement", func(w workerFolder) { w.writeChild(enginepaths.WorkerPlacementDirPrefix + "scratch") }, aborted, nil},
		{"touch only", func(w workerFolder) { w.touch("main.go") }, aborted, nil},
		{"same bytes", func(w workerFolder) { w.writeBytes("main.go", []byte("package main\n")) }, aborted, nil},
		{"ordinary hidden folder", func(w workerFolder) { w.writeChild(".lycaon-work") }, pending, []workspace.BranchEntry{{Path: ".lycaon-work", Kind: layeredfs.EntryDirectory}, {Path: ".lycaon-work/x", Kind: layeredfs.EntryRegular}}},
		{"project output", func(w workerFolder) { w.writeChild("tool-output") }, pending, []workspace.BranchEntry{{Path: "tool-output", Kind: layeredfs.EntryDirectory}, {Path: "tool-output/x", Kind: layeredfs.EntryRegular}}},
		{"settings", func(w workerFolder) { w.writeChild(settingsoverlay.DirName()) }, aborted, nil},
		{"settings beside edit", func(w workerFolder) { w.writeChild(settingsoverlay.DirName()); w.write("main.go") }, pending, []workspace.BranchEntry{edit}},
		{"socket left", workerFolder.socket, aborted, nil},
		{"pipe left", func(w workerFolder) { w.pipe("events") }, aborted, nil},
		{"pipe replaces file", func(w workerFolder) {
			w.remove("main.go")
			w.pipe("main.go")
		}, pending, []workspace.BranchEntry{deleted}},
		{"delete open file", workerFolder.deleteOpen, pending, []workspace.BranchEntry{deleted}},
		{"create and remove", func(w workerFolder) {
			w.write("scratch")
			w.remove("scratch")
		}, aborted, nil},
		{"save by rename", func(w workerFolder) {
			w.write("scratch")
			w.rename("scratch", "main.go")
		}, pending, []workspace.BranchEntry{edit}},
		{"rename file", func(w workerFolder) {
			w.rename("main.go", "next.go")
		}, pending, []workspace.BranchEntry{deleted, {Path: "next.go", Kind: layeredfs.EntryRegular}}},
		{"reuse source", func(w workerFolder) {
			w.rename("main.go", "next.go")
			w.write("main.go")
			w.rename("main.go", "other.go")
		}, pending, []workspace.BranchEntry{deleted, {Path: "next.go", Kind: layeredfs.EntryRegular}, {Path: "other.go", Kind: layeredfs.EntryRegular}}},
		{"reuse intermediate", func(w workerFolder) {
			w.rename("main.go", "next.go")
			w.rename("next.go", "final.go")
			w.write("next.go")
		}, pending, []workspace.BranchEntry{{Path: "final.go", Kind: layeredfs.EntryRegular}, deleted, {Path: "next.go", Kind: layeredfs.EntryRegular}}},
		{"nested lock name", func(w workerFolder) { w.write("before/.provision.lock") }, pending, []workspace.BranchEntry{{Path: "before/.provision.lock", Kind: layeredfs.EntryRegular}}},
		{"rename folder", func(w workerFolder) {
			w.rename("before", "after")
		}, pending, []workspace.BranchEntry{
			{Path: "after", Kind: layeredfs.EntryDirectory},
			{Path: "after/child", Kind: layeredfs.EntryRegular},
			{Path: "before", Kind: layeredfs.EntryDirectory, Deleted: true},
			{Path: "before/child", Kind: layeredfs.EntryRegular, Deleted: true},
		}},
		{"delete file", func(w workerFolder) { w.remove("main.go") }, pending, []workspace.BranchEntry{deleted}},
		{"edit with socket", func(w workerFolder) {
			w.write("main.go")
			w.socket()
		}, pending, []workspace.BranchEntry{edit}},
	}
	for _, folder := range []string{"mounted", "copy", "baseline"} {
		for _, tc := range cases {
			t.Run(folder+"/"+tc.name, func(t *testing.T) {
				f, task, w := claimReportFolder(t, folder)
				tc.change(w)
				if folder == "mounted" {
					target := map[string]string{"reuse source": "next.go", "reuse intermediate": "final.go"}[tc.name]
					if target != "" {
						var destinations []string
						for _, mark := range readWorkerFileLists(t, task).worker.Files {
							if mark.RenamedFrom == "main.go" {
								destinations = append(destinations, mark.Path)
							}
						}
						if !slices.Equal(destinations, []string{target}) {
							t.Errorf("rename destinations %v, want only %s", destinations, target)
						}
					}
				}
				// The earlier manifest and its landing format carry no extended attributes.
				if folder == "baseline" && tc.name == "attribute only" {
					checkWorkerSave(t, f, task, aborted, nil)
				} else if folder == "baseline" && tc.name == "attribute with edits" {
					checkWorkerSave(t, f, task, pending, tc.want[1:])
				} else {
					checkWorkerSave(t, f, task, tc.merge, tc.want)
				}
			})
		}
	}
}

func (w workerFolder) attribute(rel string, remove bool) {
	const key = "user.seed"
	value := []byte("changed")
	if w.view != nil {
		testutil.FailErr(w.t, "set attribute", w.view.Core.SetXattr(w.path(rel), key, value, false))
		if remove {
			testutil.FailErr(w.t, "remove attribute", w.view.Core.RemoveXattr(w.path(rel), key, false))
		}
		return
	}
	name := filepath.Join(w.root, rel)
	testutil.FailErr(w.t, "set attribute", unix.Lsetxattr(name, key, value, 0))
	if remove {
		testutil.FailErr(w.t, "remove attribute", unix.Lremovexattr(name, key))
	}
}

func (w workerFolder) touch(rel string) {
	stamp := time.Unix(1234567, 0)
	if w.view != nil {
		_, err := w.view.Core.SetAttr(w.path(rel), layeredfs.SetAttrRequest{MTime: &stamp})
		testutil.FailErr(w.t, "touch", err)
		return
	}
	testutil.FailErr(w.t, "touch", os.Chtimes(filepath.Join(w.root, rel), stamp, stamp))
}

func (w workerFolder) writeChild(dir string) {
	var err error
	if w.view != nil {
		_, err = w.view.Core.Mkdir(w.path(dir), 0755)
	} else {
		err = os.Mkdir(filepath.Join(w.root, dir), 0755)
	}
	if !os.IsExist(err) {
		testutil.FailErr(w.t, "make directory", err)
	}
	w.write(dir + "/x")
}

type workerFolder struct {
	t    *testing.T
	root string
	view *adapter.PreparedView
}

func claimReportFolder(t *testing.T, folder string) (*layeredWorkerFixture, *api.WorkerTask, workerFolder) {
	t.Helper()
	source, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve source", err)
	testutil.FailErr(t, "seed folder", os.Mkdir(filepath.Join(source, "before"), 0o755))
	testutil.FailErr(t, "seed child", os.WriteFile(filepath.Join(source, "before", "child"), []byte("original\n"), 0o644))
	var selector *adapter.Selector
	if folder == "mounted" {
		selector = fixtureMountedSelector()
	}
	f := layeredWorkerAt(t, selector, source, workspace.Filesystem{})
	if folder == "baseline" {
		f.queue.Branches.SetWorkerWorkspaceManager(earlierFormatBranches{f.manager})
	}
	task := f.claim(t)
	w := workerFolder{t: t, root: task.WorkspaceRoot}
	switch folder {
	case "mounted":
		w.view = requireMountedView(t, f.selector, w.root)
	case "copy":
		if state, ok := workspace.BranchWorkspaceState(w.root); !ok || state.Adapter.AdapterID != adapter.AdapterEagerCopy {
			t.Fatalf("expected copy, got %+v", state)
		}
	case "baseline":
		checkpoints, formatErr := workspace.BranchUsesCheckpoints(w.root)
		testutil.FailErr(t, "read folder format", formatErr)
		if task.WorkspaceBaselinePath == "" || checkpoints {
			t.Fatal("missing baseline without a view")
		}
	}
	return f, task, w
}

func (w workerFolder) path(name string) layeredfs.QualifiedPath {
	return layeredfs.QualifiedPath{RootID: w.view.PrimaryRootID, Rel: name}
}

func (w workerFolder) socket() {
	if w.view != nil {
		_, err := w.view.Core.Mknod(w.path("socket"), os.ModeSocket|0o600)
		testutil.FailErr(w.t, "create socket", err)
		return
	}
	// The worker root alone can exceed the Unix socket address limit.
	w.t.Chdir(w.root)
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: "socket", Net: "unix"})
	testutil.FailErr(w.t, "bind socket", err)
	listener.SetUnlinkOnClose(false)
	testutil.FailErr(w.t, "leave socket", listener.Close())
}

func (w workerFolder) pipe(name string) {
	if w.view != nil {
		_, err := w.view.Core.Mknod(w.path(name), os.ModeNamedPipe|0o600)
		testutil.FailErr(w.t, "create pipe", err)
		return
	}
	testutil.FailErr(w.t, "create pipe", syscall.Mkfifo(filepath.Join(w.root, name), 0o600))
}

func (w workerFolder) write(name string) {
	w.writeBytes(name, []byte("package changed\n"))
}

func (w workerFolder) writeBytes(name string, body []byte) {
	if w.view != nil {
		_, err := w.view.Core.WriteFile(w.path(name), body, 0o644)
		testutil.FailErr(w.t, "write file", err)
		return
	}
	testutil.FailErr(w.t, "write file", os.WriteFile(filepath.Join(w.root, name), body, 0o644))
}

func (w workerFolder) remove(name string) {
	if w.view != nil {
		testutil.FailErr(w.t, "unlink file", w.view.Core.Unlink(w.path(name), false))
		return
	}
	testutil.FailErr(w.t, "unlink file", os.Remove(filepath.Join(w.root, name)))
}

func (w workerFolder) rename(from, to string) {
	if w.view != nil {
		testutil.FailErr(w.t, "rename", w.view.Core.Rename(w.path(from), w.path(to)))
		return
	}
	testutil.FailErr(w.t, "rename", os.Rename(filepath.Join(w.root, from), filepath.Join(w.root, to)))
}

func (w workerFolder) deleteOpen() {
	if w.view != nil {
		core := w.view.Core
		handle, _, err := core.Open(w.path("main.go"), layeredfs.OpenReadWrite, 0)
		testutil.FailErr(w.t, "open file", err)
		w.t.Cleanup(func() { testutil.FailErr(w.t, "close handle", core.CloseHandle(handle)) })
		w.rename("main.go", "placeholder")
		core.MarkTransientName(w.path("placeholder"))
		return
	}
	file, err := os.Open(filepath.Join(w.root, "main.go"))
	testutil.FailErr(w.t, "open file", err)
	w.t.Cleanup(func() { testutil.FailErr(w.t, "close file", file.Close()) })
	w.remove("main.go")
}

func checkWorkerSave(t *testing.T, f *layeredWorkerFixture, task *api.WorkerTask, merge api.WorkerMergeStatus, want []workspace.BranchEntry) {
	t.Helper()
	ctx := t.Context()
	// Capture the per-path kinds before completion can release the view. The
	// persisted report carries paths and counts, but no kind for each path.
	survey, surveyErr := workspace.InspectBranch(ctx, task.WorkspaceRoot, workspace.SettleBranch, workspace.BranchEvidence{
		StateRoot: task.WorkspaceStateRoot, Baseline: task.WorkspaceBaselinePath,
	})
	live := readWorkerFileLists(t, task)
	won, err := f.queue.Complete(ctx, task, api.WorkerResult{Status: "complete"})
	testutil.FailErr(t, "complete worker", err)
	testutil.FailErr(t, "inspect worker changes", surveyErr)
	done, ok, err := f.queue.store.readTask(ctx, task.ID)
	testutil.FailErr(t, "read settled worker", err)
	if !won || !ok || done.Status != api.WorkerStatusComplete || done.Result == nil || done.Result.Status != "complete" {
		t.Fatalf("want complete and %s, committed=%v task=%+v", merge, won, done)
	}
	if done.MergeStatus != merge {
		t.Errorf("merge status %q, want %q", done.MergeStatus, merge)
	}
	report := done.Result.ChangeReport
	if report == nil || report.WorkspaceDirty || !slices.Equal(report.ChangedPaths, survey.Paths()) {
		t.Fatalf("report %+v disagrees with inspection %+v", report, survey.Entries)
	}

	if task.WorkspaceBaselinePath != "" && merge == api.WorkerMergeStatusPending {
		if done.WorkspaceOverlayPath == "" {
			t.Fatal("missing sealed overlay")
		}
		_, err = publishCapture(ctx, done, survey.Roots, f.queue.store.getTask, f.manager)
		testutil.FailErr(t, "publish sealed overlay", err)
	}
	_, manifest, published, err := session.OpenTaskCheckpointStore(ctx, done, "")
	testutil.FailErr(t, "open saved checkpoint", err)
	if published != (merge == api.WorkerMergeStatusPending) {
		t.Errorf("want merge=%s, got checkpoint=%q", merge, manifest.CheckpointID)
	}
	var saved []workspace.BranchEntry
	for _, entry := range manifest.Entries {
		if entry.Path.RootID != task.WorkspaceRootID {
			t.Fatalf("unexpected checkpoint root for %+v", entry.Path)
		}
		kind := entry.Kind
		if entry.Deleted {
			kind = entry.Base.Kind
		}
		saved = append(saved, workspace.BranchEntry{Path: entry.Path.Rel, Kind: kind, Deleted: entry.Deleted})
	}
	slices.SortFunc(saved, func(a, b workspace.BranchEntry) int { return strings.Compare(a.Path, b.Path) })
	if task.WorkspaceBaselinePath == "" {
		live.compare(t, task.WorkspaceRootID, saved)
	}
	if !slices.Equal(saved, survey.Entries) {
		t.Errorf("reported %+v, saved %+v", survey.Entries, saved)
	}
	// Baseline overlays store leaves only. The summary also counts only
	// leaves here because both renamed directories contain a changed child.
	leaves := slices.DeleteFunc(slices.Clone(want), func(e workspace.BranchEntry) bool {
		return e.Kind == layeredfs.EntryDirectory
	})
	if task.WorkspaceBaselinePath != "" {
		want = leaves
	}
	if !slices.Equal(saved, want) {
		t.Fatalf("saved %+v, want %+v", saved, want)
	}
	var deleted int
	for _, entry := range leaves {
		if entry.Deleted {
			deleted++
		}
	}
	if report.Changed == nil {
		if len(leaves) != 0 {
			t.Fatal("missing change summary")
		}
	} else if report.Changed.Files != len(leaves) || report.Changed.Deleted != deleted || report.Changed.Directories != 0 {
		t.Fatalf("wrong file counts for %+v: %+v", saved, report.Changed)
	}
}

type workerFileLists struct {
	branch []workspacebaseline.Change
	worker workspace.WorkerTreeChangeSet
}

func readWorkerFileLists(t *testing.T, task *api.WorkerTask) workerFileLists {
	t.Helper()
	if task.WorkspaceBaselinePath != "" {
		return workerFileLists{}
	}
	roots, err := workspace.BranchRootRefs(task.WorkspaceRoot)
	testutil.FailErr(t, "resolve branch roots", err)
	rows, ok, err := workspace.BranchTreeChanges(t.Context(), task.WorkspaceStateRoot, task.WorkspaceRoot, roots)
	if err != nil || !ok {
		t.Errorf("branch tree available=%v err=%v", ok, err)
	}
	marks, err := workspace.ComputeWorkerTreeChanges(t.Context(), task.WorkspaceStateRoot, task.WorkspaceRoot, roots)
	if err != nil {
		t.Errorf("worker tree changes: %v", err)
	}
	return workerFileLists{branch: rows, worker: marks}
}

func (live workerFileLists) compare(t *testing.T, rootID string, saved []workspace.BranchEntry) {
	t.Helper()
	var files []workspace.BranchEntry
	var present, removed []string
	for _, entry := range saved {
		if entry.Kind == layeredfs.EntryDirectory {
			continue
		}
		files = append(files, entry)
		if entry.Deleted {
			removed = append(removed, entry.Path)
		} else {
			present = append(present, entry.Path)
		}
	}
	if !slices.EqualFunc(live.branch, files, func(row workspacebaseline.Change, file workspace.BranchEntry) bool {
		return row.RootID == rootID && row.Path == file.Path && (row.Kind == workspacebaseline.ChangeDeleted) == file.Deleted
	}) {
		t.Errorf("branch tree %+v, saved files %+v", live.branch, files)
	}
	// A displayed rename accounts for its source in place of a deletion mark.
	deleted := live.worker.Deleted
	for _, mark := range live.worker.Files {
		if mark.Kind == workspace.WorkerChangeRenamed {
			if !slices.Contains(removed, mark.RenamedFrom) {
				t.Errorf("rename %+v without a saved deletion in %+v", mark, saved)
			}
			deleted++
		}
	}
	if live.worker.UnmappedChanges != 0 || deleted != len(removed) || !slices.EqualFunc(live.worker.Files, present, func(mark workspace.WorkerFileChange, path string) bool {
		return mark.RootID == rootID && mark.Path == path
	}) {
		t.Errorf("worker tree %+v, saved files %+v", live.worker, files)
	}
}
