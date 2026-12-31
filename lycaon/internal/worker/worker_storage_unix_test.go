//go:build darwin || linux

package worker

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"github.com/lycaon/lycaon/internal/overlayplan"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/backup"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/sourceblob"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testvolume"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
	"golang.org/x/sys/unix"
)

// A claim on a second volume stores only its logical address, survives the
// volume going away and returning, and travels in a backup to another device.
func TestPlacedWorkerSurvivesEjectAndRelocatesThroughBackup(t *testing.T) {
	volume, ran := testvolume.New(t, testvolume.Movable)
	if ran {
		return
	}
	ctx := t.Context()
	project := volume.Dir(t, "project")
	testutil.FailErr(t, "seed source", os.WriteFile(filepath.Join(project, "main.go"), []byte("package before\n"), 0o600))
	database := testdbfixture.Open(t, "store.db")
	testdbseed.InsertProjectRootWithID(t, database, testdbseed.DefaultProjectID, "root-id", project)
	dataDir := testbaseline.DataDir(t, database)
	queue := NewSQLServices(database, 1).Queue
	queue.Branches.SetBaselineStore(sourceledger.New(database, filepath.Join(dataDir, "source-content"), sourceledger.Timing{}).Baselines)
	queue.Branches.SetWorkerWorkspaceManager(workspace.NewManager(enginepaths.WorkerBranchesRootUnder(dataDir), platform.NewSelector(platform.Config{}), workspace.Filesystem{CloneFile: testvolume.CopyAsClone}))
	id, err := queue.Enqueue(ctx, api.WorkerTask{ProjectID: testdbseed.DefaultProjectID, WorkspacePath: project, WorkspaceRootID: "root-id", Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"."}}, AgentType: "implementer", Prompt: "edit", Brief: "edit"})
	testutil.FailErr(t, "enqueue", err)
	_, err = queue.ClaimNext(ctx, ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
	testutil.FailErr(t, "claim", err)
	task, err := queue.Branches.ClaimWorkerBranch(ctx, id)
	testutil.FailErr(t, "claim branch", err)
	root := task.WorkspaceRoot
	if !strings.HasPrefix(root, volume.Root+string(filepath.Separator)) {
		t.Fatalf("branch is not on the source's volume: %s", root)
	}
	testutil.FailErr(t, "worker edit", os.WriteFile(filepath.Join(root, "main.go"), []byte("package unfinished\n"), 0o600))

	var stored string
	testutil.FailErr(t, "read stored address", database.QueryRowContext(ctx, `SELECT workspace_relpath FROM worker_jobs WHERE id=?`, id).Scan(&stored))
	if !filepath.IsLocal(stored) || !strings.HasPrefix(stored, enginepaths.WorkerBranchesDirName+"/") {
		t.Fatalf("the store holds a volume path: %s", stored)
	}
	read, ok := queue.reads.Get(id)
	if !ok || read.WorkspaceRoot != root {
		t.Fatalf("resolved root = %+v", read)
	}

	volume.Eject(t)
	read, ok = queue.reads.Get(id)
	if !ok || read.WorkspaceRoot != root {
		t.Fatalf("resolved root while ejected = %+v", read)
	}
	if _, _, _, err := queue.Branches.EnsureWorkerBranch(ctx, id); !errors.Is(err, ErrWorkerBranchUnavailable) {
		t.Fatalf("ensure while ejected = %v", err)
	}
	testutil.FailErr(t, "upgrade readiness with an absent volume", backup.ValidateLiveReferences(ctx, database, dataDir))
	createOpts := backup.CreateOpts{ConfigDir: dataDir, DBPath: filepath.Join(dataDir, "store.db"), SQLDB: database, AppVersion: "test", SchemaUserVersion: db.SchemaVersion}
	if _, err := backup.Create(ctx, createOpts, filepath.Join(t.TempDir(), "absent.zip")); !errors.Is(err, backup.ErrCaptureIncomplete) {
		t.Fatalf("backup with an absent unsealed tree = %v", err)
	}

	volume.Remount(t)
	_, lease, _, err := queue.Branches.EnsureWorkerBranch(ctx, id)
	testutil.FailErr(t, "ensure after remount", err)
	body, err := os.ReadFile(filepath.Join(lease.Root, "main.go"))
	lease.Release()
	testutil.FailErr(t, "read after remount", err)
	if string(body) != "package unfinished\n" {
		t.Fatalf("edit after remount = %q", body)
	}

	relocatedServices, _ := relocateWorkerInstallation(t, database, id)
	relocated := relocatedServices.Queue
	moved, ok := relocated.reads.Get(id)
	if !ok || strings.HasPrefix(moved.WorkspaceRoot, volume.Root) {
		t.Fatalf("restored root = %+v", moved)
	}
	body, err = os.ReadFile(filepath.Join(moved.WorkspaceRoot, "main.go"))
	testutil.FailErr(t, "read restored edit", err)
	if string(body) != "package unfinished\n" {
		t.Fatalf("restored edit = %q", body)
	}
	if _, err := workspace.LoadBranchLayout(moved.WorkspaceRoot); err != nil {
		t.Fatalf("restored layout: %v", err)
	}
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

func (w workerFolder) pipe(name string) {
	if w.view != nil {
		_, err := w.view.Core.Mknod(w.path(name), os.ModeNamedPipe|0o600)
		testutil.FailErr(w.t, "create pipe", err)
		return
	}
	testutil.FailErr(w.t, "create pipe", syscall.Mkfifo(filepath.Join(w.root, name), 0o600))
}

func TestLandWorkerMetadata(t *testing.T) {
	for _, kind := range []string{"file", "directory"} {
		for _, scenario := range []string{"remove only", "remove one", "other attribute", "attribute conflict", "project mode", "project attribute", "new", "replacement", "mode conflict"} {
			t.Run(kind+"/"+scenario, func(t *testing.T) { landWorkerMetadata(t, kind, scenario) })
		}
	}
	for _, scenario := range []string{"hard links", "link before", "matching link", "different link", "zero mode"} {
		t.Run(scenario, func(t *testing.T) { landWorkerMetadata(t, "file", scenario) })
	}
}

func landWorkerMetadata(t *testing.T, kind, scenario string) {
	const name = "item"
	sibling := ""
	switch scenario {
	case "hard links":
		sibling = "sibling"
	case "link before", "matching link", "different link":
		sibling = "first"
	}
	const key = "user.seed"
	const second = "user.second"
	directory := kind == "directory"
	source := t.TempDir()
	target := filepath.Join(source, name)
	set := func(k, v string) { testutil.FailErr(t, "project attribute", unix.Lsetxattr(target, k, []byte(v), 0)) }
	if scenario != "new" {
		if directory != (scenario == "replacement") {
			testutil.FailErr(t, "seed directory", os.Mkdir(target, 0755))
		} else {
			testutil.FailErr(t, "seed file", os.WriteFile(target, []byte("base"), 0644))
		}
		set(key, "base")
		if scenario == "remove one" {
			set(second, "kept")
		}
	}
	f := layeredWorkerAt(t, fixtureMountedSelector(), source, workspace.Filesystem{})
	task := f.claim(t)
	w := workerFolder{t: t, root: task.WorkspaceRoot, view: requireMountedView(t, f.selector, task.WorkspaceRoot)}
	core, qp := w.view.Core, w.path(name)
	mode := os.FileMode(0644)
	if directory {
		mode = 0755
	}
	want := "worker"
	var extra string
	done := f.completeWithChange(t, task, func() {
		switch scenario {
		case "zero mode":
			want = "base"
			mode = 0
			_, err := core.SetAttr(qp, layeredfs.SetAttrRequest{Mode: &mode})
			testutil.FailErr(t, "clear permissions", err)
		case "remove only", "remove one":
			testutil.FailErr(t, "remove attribute", core.RemoveXattr(qp, key, false))
			want = ""
			if scenario == "remove one" {
				extra = "kept"
			}
		case "project attribute", "project mode", "mode conflict":
			if directory && scenario == "project mode" {
				testutil.FailErr(t, "worker attribute", core.SetXattr(qp, key, []byte(want), false))
				break
			}
			want = "base"
			if directory || scenario == "mode conflict" {
				mode = 0700
				_, err := core.SetAttr(qp, layeredfs.SetAttrRequest{Mode: &mode})
				testutil.FailErr(t, "worker mode", err)
			} else {
				w.write(name)
			}
		case "replacement", "new":
			if scenario == "replacement" {
				err := core.Rename(qp, w.path("prior"))
				testutil.FailErr(t, "move earlier entry", err)
			}
			if directory {
				_, err := core.Mkdir(qp, mode)
				testutil.FailErr(t, "create directory", err)
			} else {
				w.write(name)
			}
			testutil.FailErr(t, "attribute on new entry", core.SetXattr(qp, key, []byte(want), false))
		default:
			testutil.FailErr(t, "worker attribute", core.SetXattr(qp, key, []byte(want), false))
			if sibling != "" {
				_, err := core.Link(qp, w.path(sibling))
				testutil.FailErr(t, "worker link", err)
			}
		}
	})
	if done.Result == nil || done.Result.ChangeReport == nil || !slices.Contains(done.Result.ChangeReport.ChangedPaths, name) {
		t.Fatalf("missing worker change: %+v", done.Result)
	}
	_, manifest, published, err := session.OpenTaskCheckpointStore(t.Context(), done, "")
	testutil.FailErr(t, "read publication", err)
	saved := false
	for _, entry := range manifest.Entries {
		if entry.Path == qp {
			saved = true
			value, ok := entry.Final.Xattrs[key]
			if string(value) != want || ok != (want != "") {
				t.Fatalf("saved attributes: %v", entry.Final.Xattrs)
			}
		}
	}
	if !published || !saved {
		t.Fatalf("missing publication of %s", name)
	}
	switch scenario {
	case "matching link", "different link":
		other := filepath.Join(source, sibling)
		testutil.FailErr(t, "write matching file", os.WriteFile(other, []byte("base"), 0644))
		testutil.FailErr(t, "set matching attribute", unix.Lsetxattr(other, key, []byte(want), 0))
		if scenario == "different link" {
			testutil.FailErr(t, "distinct permissions", os.Chmod(other, 0600))
		}
	case "other attribute", "hard links", "link before":
		if sibling != "" {
			mode = 0600
			testutil.FailErr(t, "change link mode", os.Chmod(target, mode))
		}
		extra = "person"
		set(second, extra)
	case "attribute conflict":
		set(key, "person")
	case "project attribute":
		want = "person"
		set(key, want)
	case "project mode", "mode conflict":
		mode = 0600
		if directory {
			mode = 0750
		}
		testutil.FailErr(t, "change project mode", os.Chmod(target, mode))
	}
	result, err := newMergeServiceForFixture(t, f).PromoteOverlay(t.Context(), "", task.ID, api.PromoteOverlayInput{})
	switch scenario {
	case "different link":
		overlayRequireRejectCode(t, err, policycode.OverlayPromoteConflict.String())
		want = "base"
		info, err := os.Stat(filepath.Join(source, sibling))
		testutil.FailErr(t, "inspect original second file", err)
		if info.Mode().Perm() != 0600 {
			t.Fatalf("changed second permissions: %v", info.Mode())
		}
		sibling = ""
	case "attribute conflict", "mode conflict":
		overlayRequireRejectCode(t, err, policycode.OverlayPromoteConflict.String())
		if scenario == "attribute conflict" {
			want = "person"
		}
	default:
		testutil.FailErr(t, "land", err)
		if result.Status != api.WorkerMergeStatusMerged {
			t.Fatalf("expected landing, got %+v", result)
		}
	}
	verifyLandedWorkerMetadata(t, target, source, sibling, directory, mode, map[string]string{key: want, second: extra})
}

func verifyLandedWorkerMetadata(t *testing.T, target, source, sibling string, directory bool, mode os.FileMode, wantXattrs map[string]string) {
	t.Helper()
	info, err := os.Stat(target)
	testutil.FailErr(t, "landed entry", err)
	if info.IsDir() != directory || info.Mode().Perm() != mode {
		t.Fatalf("landed mode=%v want directory=%v permissions=%v", info.Mode(), directory, mode)
	}
	if mode == 0 {
		testutil.FailErr(t, "open for attribute inspection", os.Chmod(target, 0600))
	}
	for k, value := range wantXattrs {
		if value == "" {
			size, err := unix.Llistxattr(target, nil)
			testutil.FailErr(t, "attribute names size", err)
			names := make([]byte, size)
			n, err := unix.Llistxattr(target, names)
			testutil.FailErr(t, "list attributes", err)
			for _, present := range bytes.Split(names[:n], []byte{0}) {
				if string(present) == k {
					t.Fatalf("unexpected attribute %s", k)
				}
			}
			continue
		}
		buf := make([]byte, 64)
		n, err := unix.Lgetxattr(target, k, buf)
		if err != nil || string(buf[:n]) != value {
			t.Fatalf("attribute %q: bytes=%q err=%v want=%q", k, buf, err, value)
		}
	}
	if sibling != "" {
		other, err := os.Stat(filepath.Join(source, sibling))
		testutil.FailErr(t, "read sibling", err)
		if !os.SameFile(info, other) {
			t.Fatal("landing split a worker link")
		}
	}
}

func TestBaselineLandingPreservesProjectMetadata(t *testing.T) {
	f, task, w := claimReportFolder(t, "baseline")
	done := f.completeWithChange(t, task, func() { w.write("main.go") })
	if done.Result == nil {
		t.Fatal("missing result")
	}
	path := filepath.Join(f.source, "main.go")
	testutil.FailErr(t, "set project attribute", unix.Lsetxattr(path, "user.person", []byte("person"), 0))
	result, err := newMergeServiceForFixture(t, f).PromoteOverlay(t.Context(), "", task.ID, api.PromoteOverlayInput{})
	testutil.FailErr(t, "land", err)
	if result.Status != api.WorkerMergeStatusMerged {
		t.Fatalf("result: %+v", result)
	}
	assertFileHolds(t, path, "package changed\n")
	buf := make([]byte, 16)
	n, err := unix.Lgetxattr(path, "user.person", buf)
	if err != nil || string(buf[:n]) != "person" {
		t.Fatalf("attribute: %d, %v", n, err)
	}
}

type landingHistory struct {
	*sourceledger.Store
	records              []sourceledger.RecordInput
	orderErr, versionErr error
}

func (h *landingHistory) Prepare(ctx context.Context, records []sourceledger.RecordInput) (sourceledger.PreparedRecording, error) {
	h.records = append(h.records, records...)
	return h.Store.Prepare(ctx, records)
}
func (h *landingHistory) JobPathFirstWriteOrder(context.Context, string, string) ([]sourceledger.JobPath, error) {
	return nil, h.orderErr
}
func (h *landingHistory) JobVersionForPath(context.Context, string, string, string, string) (sourceledger.JobVersion, bool, error) {
	return sourceledger.JobVersion{}, false, h.versionErr
}

func TestLandingHistory(t *testing.T) {
	for _, folder := range []string{"baseline", "mounted", "live"} {
		for _, scenario := range []string{"missing", "order", "version", "wrapped", "joined", "large", "new link", "outside link", "to link", "from link", "dangling", "folder to link", "link to folder"} {
			t.Run(folder+"/"+scenario, func(t *testing.T) {
				source, err := filepath.EvalSymlinks(t.TempDir())
				testutil.FailErr(t, "resolve project", err)
				name := "value"
				path := filepath.Join(source, name)
				target := "main.go"
				if scenario == "outside link" {
					target = filepath.Join(t.TempDir(), "outside")
					testutil.FailErr(t, "write unrelated file", os.WriteFile(target, []byte("unrelated"), 0600))
				}
				if scenario == "dangling" {
					target = "absent"
				}
				if scenario == "folder to link" {
					testutil.FailErr(t, "seed empty folder", os.Mkdir(path, 0755))
				}
				if scenario == "from link" || scenario == "link to folder" {
					testutil.FailErr(t, "seed link", os.Symlink(target, path))
				}
				if scenario == "to link" {
					testutil.FailErr(t, "seed ordinary file", os.WriteFile(path, []byte("original"), 0644))
				}
				f := layeredWorkerAt(t, fixtureMountedSelector(), source, workspace.Filesystem{})
				if folder != "mounted" {
					f.queue.Branches.SetWorkerWorkspaceManager(earlierFormatBranches{f.manager})
				}
				task := f.claim(t)
				w := workerFolder{t: t, root: task.WorkspaceRoot}
				if folder == "mounted" {
					w.view = requireMountedView(t, f.selector, w.root)
				}
				link := scenario == "dangling" || scenario == "folder to link" || scenario == "outside link" || scenario == "new link" || scenario == "to link"
				body := []byte("written")
				if scenario == "large" {
					body = bytes.Repeat([]byte("x"), sourceblob.MaxRevisionContentBytes+1)
				}
				write := func() {
					if scenario == "folder to link" {
						if w.view == nil {
							w.remove(name)
						} else {
							testutil.FailErr(t, "remove folder", w.view.Core.Unlink(w.path(name), true))
						}
					}
					if scenario == "link to folder" {
						w.remove(name)
						if w.view == nil {
							err = os.Mkdir(filepath.Join(w.root, name), 0755)
						} else {
							_, err = w.view.Core.Mkdir(w.path(name), 0755)
						}
						testutil.FailErr(t, "make folder", err)
						return
					}
					if scenario == "from link" || scenario == "to link" {
						w.remove(name)
					}
					if link {
						if w.view == nil {
							err = os.Symlink(target, filepath.Join(w.root, name))
						} else {
							_, err = w.view.Core.Symlink(target, w.path(name))
						}
						testutil.FailErr(t, "create link", err)
					} else {
						w.writeBytes(name, body)
					}
				}
				if folder == "live" {
					write()
					f.completeUnsealed(t, task)
				} else {
					f.completeWithChange(t, task, write)
				}
				svc := newMergeServiceForFixture(t, f)
				history := &landingHistory{Store: sourceledger.New(f.db, filepath.Join(testbaseline.DataDir(t, f.db), "source-content"), sourceledger.Timing{})}
				svc.SourceLedger, svc.SourceHistory = history, history
				failure := errors.New("history unreadable")
				switch scenario {
				case "missing":
					svc.SourceHistory = history.Walk
				case "order":
					history.orderErr = failure
				case "version":
					history.versionErr = failure
				case "wrapped":
					history.versionErr = fmt.Errorf("other read: %w", sql.ErrNoRows)
				case "joined":
					history.versionErr = errors.Join(sql.ErrNoRows, failure)
				}
				in := api.PromoteOverlayInput{}
				if (scenario == "from link" || scenario == "link to folder" || scenario == "folder to link") && folder != "live" {
					in.Resolutions = []api.WorkerPromoteResolution{{Path: name, Action: api.WorkerPromoteResolutionActionKeepTheirs}}
				}
				result, err := svc.PromoteOverlay(t.Context(), "", task.ID, in)
				row, ok := f.queue.reads.Get(task.ID)
				if !ok {
					t.Fatal("lost worker")
				}
				assertLandingHistoryOutcome(t, folder, scenario, path, target, link, body, history, row, result, err)
			})
		}
	}
}

func assertLandingHistoryOutcome(t *testing.T, folder, scenario, path, target string, link bool, body []byte, history *landingHistory, row *api.WorkerTask, result api.WorkerMergeResult, err error) {
	t.Helper()
	if folder == "live" && (link || scenario == "from link" || scenario == "link to folder") {
		overlayRequireRejectCode(t, err, policycode.OverlayPromoteConflict.String())
		if row.MergeStatus != api.WorkerMergeStatusPending || len(history.records) != 0 || result.OverlayPromotion != nil {
			t.Fatal("refusal changed history or claim")
		}
		switch scenario {
		case "folder to link":
			if info, statErr := os.Lstat(path); statErr != nil || !info.IsDir() {
				t.Fatalf("folder lost: %v", statErr)
			}
		case "from link", "link to folder":
			got, err := os.Readlink(path)
			if err != nil || got != target {
				t.Fatalf("link changed: %q %v", got, err)
			}
		case "to link":
			assertFileHolds(t, path, "original")
		default:
			if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("refused landing left entry: %v", err)
			}
		}
		return
	}
	if history.orderErr != nil || history.versionErr != nil {
		if err == nil || row.MergeStatus != api.WorkerMergeStatusPending || len(history.records) != 0 {
			t.Fatalf("history failure: err=%v claim=%v records=%d", err, row.MergeStatus, len(history.records))
		}
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("left project change: %v", err)
		}
		return
	}
	testutil.FailErr(t, "land", err)
	if row.MergeStatus != api.WorkerMergeStatusMerged || len(history.records) != 1 {
		t.Fatalf("claim=%v records=%d", row.MergeStatus, len(history.records))
	}
	r := history.records[0]
	if scenario == "link to folder" {
		info, statErr := os.Lstat(path)
		if statErr != nil || !info.IsDir() || string(r.Before) != target || r.AfterSize != 0 || result.OverlayPromotion != nil {
			t.Fatalf("folder after link: %v, before %q, after %d", statErr, r.Before, r.AfterSize)
		}
		return
	}
	if link {
		if r.EntryKind != sourceledger.EntryKindLink || string(r.After) != target || r.AfterSize != int64(len(target)) || result.OverlayPromotion != nil {
			t.Fatalf("link: kind=%q size=%d snapshot=%v", r.EntryKind, r.AfterSize, result.OverlayPromotion != nil)
		}
		got, err := os.Readlink(path)
		if err != nil || got != target {
			t.Fatalf("link target %q, %v", got, err)
		}
		return
	}
	if r.EntryKind != sourceledger.EntryKindFile || r.AfterSHA256 != sourceblob.ContentSHA(body) || r.AfterSize != int64(len(body)) {
		t.Fatalf("file: kind=%q size=%d", r.EntryKind, r.AfterSize)
	}
	if scenario == "from link" && (string(r.Before) != target || result.OverlayPromotion != nil) {
		t.Fatalf("before link: size=%d snapshot=%v", r.BeforeSize, result.OverlayPromotion != nil)
	}
	data, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(data, body) {
		t.Fatalf("landed %d bytes, %v", len(data), err)
	}
}

// An unsealed result has no checkpoint to stand in for either side of the choice.
func TestLiveLandingRefusesChangedEntries(t *testing.T) {
	for _, side := range []string{"project", "worker"} {
		for _, change := range []string{"mode", "attribute", "body", "identity", "parent link", "leaf link"} {
			t.Run(side+"/"+change, func(t *testing.T) {
				root, branch := t.TempDir(), t.TempDir()
				task := &api.WorkerTask{ID: "choice", WorkspacePath: root, WorkerFolders: api.WorkerFolders{WorkspaceRoot: branch}}
				promote := PromoteRootsForTask(task, nil)
				for _, dir := range []string{root, branch} {
					testutil.FailErr(t, "prepare parent", os.Mkdir(filepath.Join(dir, "folder"), 0700))
					testutil.FailErr(t, "seed file", os.WriteFile(filepath.Join(dir, "folder", "file"), []byte(dir), 0600))
				}
				choice := api.WorkerPromoteResolution{Path: "folder/file", Action: api.WorkerPromoteResolutionActionKeepTheirs}
				plan, write, err := preparePromoteResolution(t.Context(), promote, task, choice, nil, checkpoint.ManifestEntry{}, nil)
				if err != nil || !write {
					t.Fatalf("plan: %v %v", write, err)
				}
				dir := root
				if side == "worker" {
					dir = branch
				}
				parent := filepath.Join(dir, "folder")
				path := filepath.Join(parent, "file")
				switch change {
				case "mode":
					err = os.Chmod(path, 0700)
				case "body":
					err = os.WriteFile(path, []byte("new revision"), 0600)
				case "attribute":
					err = unix.Lsetxattr(path, "user.after", []byte("changed"), 0)
				case "identity":
					data, readErr := os.ReadFile(path)
					testutil.FailErr(t, "read original", readErr)
					testutil.FailErr(t, "move aside", os.Rename(path, path+".old"))
					err = os.WriteFile(path, data, 0600)
				case "parent link", "leaf link":
					if change == "parent link" {
						path = parent
					}
					testutil.FailErr(t, "move aside", os.Rename(path, path+".old"))
					err = os.Symlink(path+".old", path)
				}
				testutil.FailErr(t, "change entry", err)
				if err := verifyPromoteOriginals(t.Context(), promote, task, []promoteMutation{plan}); err == nil {
					t.Fatal("accepted a different entry")
				}
				if change == "parent link" || change == "leaf link" {
					if _, _, err := preparePromoteResolution(t.Context(), promote, task, choice, nil, checkpoint.ManifestEntry{}, nil); !errors.Is(err, errNotRegular) {
						t.Fatalf("followed link on fresh choice: %v", err)
					}
				}
			})
		}
	}
}

func TestLiveLandingDropsLinkAndMergesRegularFiles(t *testing.T) {
	f, task, w := claimReportFolder(t, "baseline")
	outside := filepath.Join(t.TempDir(), "outside")
	testutil.FailErr(t, "seed outside", os.WriteFile(outside, []byte("outside"), 0600))
	testutil.FailErr(t, "outside link", os.Symlink(outside, filepath.Join(w.root, "omit")))
	w.write("main.go")
	w.writeBytes("run", []byte("executable"))
	for _, name := range []string{"run", "before/child"} {
		testutil.FailErr(t, "set executable", os.Chmod(filepath.Join(w.root, name), 0750))
	}
	f.completeUnsealed(t, task)
	path := filepath.Join(f.source, "main.go")
	testutil.FailErr(t, "set attribute", unix.Lsetxattr(path, "user.person", []byte("person"), 0))
	svc := newMergeServiceForFixture(t, f)
	history := &landingHistory{Store: sourceledger.New(f.db, filepath.Join(testbaseline.DataDir(t, f.db), "source-content"), sourceledger.Timing{})}
	svc.SourceLedger, svc.SourceHistory = history, history
	result, err := svc.PromoteOverlay(t.Context(), "", task.ID, api.PromoteOverlayInput{Resolutions: []api.WorkerPromoteResolution{{Path: "omit", Action: api.WorkerPromoteResolutionActionDrop}}})
	testutil.FailErr(t, "land with link dropped", err)
	if result.Status != api.WorkerMergeStatusMerged || len(history.records) != 2 {
		t.Fatalf("status %v records %d", result.Status, len(history.records))
	}
	assertFileHolds(t, outside, "outside")
	if _, err := os.Lstat(filepath.Join(f.source, "omit")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("dropped link: %v", err)
	}
	assertFileHolds(t, path, "package changed\n")
	buf := make([]byte, 16)
	n, err := unix.Lgetxattr(path, "user.person", buf)
	if err != nil || string(buf[:n]) != "person" {
		t.Fatalf("attribute: %d %v", n, err)
	}
	for _, name := range []string{"run", "before/child"} {
		info, err := os.Stat(filepath.Join(f.source, name))
		testutil.FailErr(t, "stat result", err)
		if info.Mode().Perm() != 0750 {
			t.Errorf("%s mode %v", name, info.Mode())
		}
	}
}

type promoteCaptureHook func()

func (h promoteCaptureHook) RecordPromotedPrimaryPaths(context.Context, string, []tools.PrimaryMutation) {
	if h != nil {
		h()
	}
}

type promoteSessionHook struct{}

func (promoteSessionHook) OpenResults(context.Context, string, string, string) ([]overlayplan.LatestResult, error) {
	return nil, nil
}

func TestLiveNoopAndDropObservedAcrossLanding(t *testing.T) {
	type scenario struct {
		name        string
		besideWrite bool
		action      api.WorkerPromoteResolutionAction
		mutateAt    string
		mutateSide  string
		mutateKind  string
		wantErrSub  string
	}
	cases := []scenario{
		{name: "equal_alone_worker_before_first", mutateAt: "before_first", mutateSide: "worker", mutateKind: "content", wantErrSub: "same.txt"},
		{name: "equal_alone_worker_before_settle", mutateAt: "before_settle", mutateSide: "worker", mutateKind: "content", wantErrSub: "same.txt"},
		{name: "equal_alone_project_before_first", mutateAt: "before_first", mutateSide: "project", mutateKind: "content", wantErrSub: "same.txt"},
		{name: "equal_beside_write_worker_before_first", besideWrite: true, mutateAt: "before_first", mutateSide: "worker", mutateKind: "content", wantErrSub: "same.txt"},
		{name: "equal_beside_write_worker_before_settle", besideWrite: true, mutateAt: "before_settle", mutateSide: "worker", mutateKind: "content", wantErrSub: "same.txt"},
		{name: "equal_beside_write_project_before_first", besideWrite: true, mutateAt: "before_first", mutateSide: "project", mutateKind: "content", wantErrSub: "same.txt"},
		{name: "equal_perm_only_worker_before_settle", mutateAt: "before_settle", mutateSide: "worker", mutateKind: "perm", wantErrSub: "same.txt"},
		{name: "equal_perm_only_project_before_first", mutateAt: "before_first", mutateSide: "project", mutateKind: "perm", wantErrSub: "same.txt"},
		{name: "drop_alone_worker_before_first", action: api.WorkerPromoteResolutionActionDrop, mutateAt: "before_first", mutateSide: "worker", mutateKind: "content", wantErrSub: "same.txt"},
		{name: "drop_alone_worker_before_settle", action: api.WorkerPromoteResolutionActionDrop, mutateAt: "before_settle", mutateSide: "worker", mutateKind: "content", wantErrSub: "same.txt"},
		{name: "drop_beside_write_worker_before_settle", besideWrite: true, action: api.WorkerPromoteResolutionActionDrop, mutateAt: "before_settle", mutateSide: "worker", mutateKind: "content", wantErrSub: "same.txt"},
		{name: "keep_ours_worker_before_settle", besideWrite: true, action: api.WorkerPromoteResolutionActionKeepOurs, mutateAt: "before_settle", mutateSide: "worker", mutateKind: "content", wantErrSub: "same.txt"},
		{name: "drop_perm_only_project_before_first", action: api.WorkerPromoteResolutionActionDrop, mutateAt: "before_first", mutateSide: "project", mutateKind: "perm", wantErrSub: "same.txt"},
		{name: "new_file_under_new_name_before_settle", besideWrite: true, mutateAt: "before_settle", mutateSide: "worker", mutateKind: "new_file", wantErrSub: "late.txt"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f, task, w := claimReportFolder(t, "baseline")
			testutil.FailErr(t, "seed same in project", os.WriteFile(filepath.Join(f.source, "same.txt"), []byte("equal\n"), 0o644))
			w.writeBytes("same.txt", []byte("equal\n"))
			if tc.besideWrite {
				w.write("main.go")
			}
			f.completeUnsealed(t, task)
			origMain, err := os.ReadFile(filepath.Join(f.source, "main.go"))
			testutil.FailErr(t, "read orig main", err)

			mutated := false
			mutate := func() {
				if mutated {
					return
				}
				mutated = true
				targetRoot := w.root
				if tc.mutateSide == "project" {
					targetRoot = f.source
				}
				switch tc.mutateKind {
				case "content":
					testutil.FailErr(t, "mutate content", os.WriteFile(filepath.Join(targetRoot, "same.txt"), []byte("changed during landing\n"), 0o644))
				case "perm":
					testutil.FailErr(t, "mutate perm", os.Chmod(filepath.Join(targetRoot, "same.txt"), 0o755))
				case "new_file":
					testutil.FailErr(t, "create late file", os.WriteFile(filepath.Join(w.root, "late.txt"), []byte("new\n"), 0o644))
				}
			}

			svc := newMergeServiceForFixture(t, f)
			if tc.mutateAt == "before_first" {
				svc.Captures = promoteCaptureHook(mutate)
			} else {
				svc.beforeSettle = func(context.Context) { mutate() }
			}
			var in api.PromoteOverlayInput
			if tc.action != "" {
				in.Resolutions = []api.WorkerPromoteResolution{{Path: "same.txt", Action: tc.action}}
			}
			_, err = svc.PromoteOverlay(t.Context(), "", task.ID, in)
			if err == nil || !strings.Contains(err.Error(), tc.wantErrSub) {
				t.Fatalf("PromoteOverlay err = %v, want substring %q", err, tc.wantErrSub)
			}
			assertFileHolds(t, filepath.Join(f.source, "main.go"), string(origMain))
			gotTask, ok := f.queue.reads.Get(task.ID)
			if !ok || gotTask.MergeStatus != api.WorkerMergeStatusPending {
				t.Fatalf("task status = %v (ok=%v), want pending", gotTask, ok)
			}
		})
	}
}

func TestLiveDropSpecialAndOversizedEntries(t *testing.T) {
	kinds := []string{"link", "pipe", "folder", "oversized"}
	for _, kind := range kinds {
		for _, mutateDuring := range []bool{false, true} {
			name := kind + "/unchanged"
			if mutateDuring {
				name = kind + "/changed"
			}
			t.Run(name, func(t *testing.T) {
				f, task, w := claimReportFolder(t, "baseline")
				w.write("main.go")
				var dropPath string
				switch kind {
				case "link":
					dropPath = "drop-link"
					testutil.FailErr(t, "seed link", os.Symlink("target-a", filepath.Join(w.root, dropPath)))
				case "pipe":
					dropPath = "before/child"
					testutil.FailErr(t, "remove child", os.Remove(filepath.Join(w.root, dropPath)))
					testutil.FailErr(t, "create pipe", syscall.Mkfifo(filepath.Join(w.root, dropPath), 0o600))
				case "folder":
					dropPath = "before/child"
					testutil.FailErr(t, "remove child", os.Remove(filepath.Join(w.root, dropPath)))
					testutil.FailErr(t, "mkdir", os.Mkdir(filepath.Join(w.root, dropPath), 0o755))
					testutil.FailErr(t, "seed child", os.WriteFile(filepath.Join(w.root, dropPath, "nested.txt"), []byte("x\n"), 0o644))
				case "oversized":
					dropPath = "huge.bin"
					big := bytes.Repeat([]byte("a"), promoteConflictMaxFileBytes+1024)
					testutil.FailErr(t, "write huge file", os.WriteFile(filepath.Join(w.root, dropPath), big, 0o644))
				}
				f.completeUnsealed(t, task)
				beforeSource := snapshotProjectEntries(t, f.source)

				svc := newMergeServiceForFixture(t, f)
				if mutateDuring {
					mutated := false
					svc.beforeSettle = func(context.Context) {
						if mutated {
							return
						}
						mutated = true
						p := filepath.Join(w.root, dropPath)
						switch kind {
						case "link":
							testutil.FailErr(t, "remove link", os.Remove(p))
							testutil.FailErr(t, "relink", os.Symlink("target-b", p))
						case "pipe":
							testutil.FailErr(t, "chmod pipe", os.Chmod(p, 0o640))
						case "folder":
							testutil.FailErr(t, "chmod folder", os.Chmod(p, 0o700))
						case "oversized":
							f, openErr := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0)
							testutil.FailErr(t, "open huge", openErr)
							_, writeErr := f.WriteString("more")
							testutil.FailErr(t, "append huge", writeErr)
							testutil.FailErr(t, "close huge", f.Close())
						}
					}
				}

				resolutions := []api.WorkerPromoteResolution{{Path: dropPath, Action: api.WorkerPromoteResolutionActionDrop}}
				if kind == "folder" {
					resolutions = append(resolutions, api.WorkerPromoteResolution{Path: dropPath + "/nested.txt", Action: api.WorkerPromoteResolutionActionDrop})
				}
				res, err := svc.PromoteOverlay(t.Context(), "", task.ID, api.PromoteOverlayInput{Resolutions: resolutions})
				if !mutateDuring {
					testutil.FailErr(t, "land with drop", err)
					if res.Status != api.WorkerMergeStatusMerged {
						t.Fatalf("status = %v, want merged", res.Status)
					}
					assertFileHolds(t, filepath.Join(f.source, "main.go"), "package changed\n")
					return
				}
				if err == nil || !strings.Contains(err.Error(), dropPath) {
					t.Fatalf("PromoteOverlay err = %v, want path %q", err, dropPath)
				}
				afterSource := snapshotProjectEntries(t, f.source)
				if !slices.Equal(beforeSource, afterSource) {
					t.Fatalf("refused change modified project entries:\nbefore=%v\nafter =%v", beforeSource, afterSource)
				}
				gotTask, ok := f.queue.reads.Get(task.ID)
				if !ok || gotTask.MergeStatus != api.WorkerMergeStatusPending {
					t.Fatalf("task status = %v (ok=%v), want pending", gotTask, ok)
				}
			})
		}
	}
}

func snapshotProjectEntries(t *testing.T, root string) []string {
	t.Helper()
	var entries []string
	err := filepath.WalkDir(root, func(p string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		info, err := os.Lstat(p)
		if err != nil {
			return err
		}
		switch {
		case info.Mode()&os.ModeSymlink != 0:
			target, err := os.Readlink(p)
			if err != nil {
				return err
			}
			entries = append(entries, fmt.Sprintf("L:%s->%s", filepath.ToSlash(rel), target))
		case info.IsDir():
			entries = append(entries, fmt.Sprintf("D:%s", filepath.ToSlash(rel)))
		default:
			raw, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			entries = append(entries, fmt.Sprintf("F:%s:%s", filepath.ToSlash(rel), string(raw)))
		}
		return nil
	})
	testutil.FailErr(t, "snapshot project entries", err)
	slices.Sort(entries)
	return entries
}

func TestLiveDropUnreadableEntryFailsClosedAndNamesPath(t *testing.T) {
	f, task, w := claimReportFolder(t, "baseline")
	w.write("main.go")
	lockedDir := filepath.Join(w.root, "locked")
	testutil.FailErr(t, "mkdir locked", os.Mkdir(lockedDir, 0o755))
	testutil.FailErr(t, "seed locked child", os.WriteFile(filepath.Join(lockedDir, "secret.txt"), []byte("x\n"), 0o644))
	f.completeUnsealed(t, task)
	origMain, err := os.ReadFile(filepath.Join(f.source, "main.go"))
	testutil.FailErr(t, "read orig main", err)

	svc := newMergeServiceForFixture(t, f)
	locked := false
	svc.Captures = promoteCaptureHook(func() {
		if locked {
			return
		}
		locked = true
		testutil.FailErr(t, "chmod locked 000", os.Chmod(lockedDir, 0o000))
	})
	t.Cleanup(func() { _ = os.Chmod(lockedDir, 0o755) })

	_, err = svc.PromoteOverlay(t.Context(), "", task.ID, api.PromoteOverlayInput{
		Resolutions: []api.WorkerPromoteResolution{
			{Path: "locked", Action: api.WorkerPromoteResolutionActionDrop},
			{Path: "locked/secret.txt", Action: api.WorkerPromoteResolutionActionDrop},
		},
	})
	if err == nil || !strings.Contains(err.Error(), "locked/secret.txt") {
		t.Fatalf("PromoteOverlay err = %v, want locked/secret.txt", err)
	}
	assertFileHolds(t, filepath.Join(f.source, "main.go"), string(origMain))
	gotTask, ok := f.queue.reads.Get(task.ID)
	if !ok || gotTask.MergeStatus != api.WorkerMergeStatusPending {
		t.Fatalf("task status = %v (ok=%v), want pending", gotTask, ok)
	}
}

func TestHunkResolutionReopensWhenProjectShortenedOrDeleted(t *testing.T) {
	for _, mutation := range []string{"shortened", "deleted"} {
		t.Run(mutation, func(t *testing.T) {
			f, task, w := claimReportFolder(t, "baseline")
			testutil.FailErr(t, "seed main", os.WriteFile(filepath.Join(f.source, "main.go"), []byte("line1\nline2\nline3\nline4\nline5\n"), 0o644))
			w.writeBytes("main.go", []byte("line1\nworker2\nline3\nline4\nline5\n"))
			f.completeUnsealed(t, task)
			testutil.FailErr(t, "project edit", os.WriteFile(filepath.Join(f.source, "main.go"), []byte("line1\nproject2\nline3\nline4\nline5\n"), 0o644))

			svc := newMergeServiceForFixture(t, f)
			_, err := svc.PromoteOverlay(t.Context(), "", task.ID, api.PromoteOverlayInput{})
			overlayRequireRejectCode(t, err, policycode.OverlayPromoteConflict.String())

			if mutation == "shortened" {
				testutil.FailErr(t, "shorten project", os.WriteFile(filepath.Join(f.source, "main.go"), []byte("only1\n"), 0o644))
			} else {
				testutil.FailErr(t, "delete project", os.Remove(filepath.Join(f.source, "main.go")))
			}
			_, err = svc.PromoteOverlay(t.Context(), "", task.ID, api.PromoteOverlayInput{
				Resolutions: []api.WorkerPromoteResolution{{
					Path:   "main.go",
					Action: api.WorkerPromoteResolutionActionKeepBoth,
					Hunks:  []api.WorkerPromoteHunkResolution{{StartLine: 2, EndLine: 5, Content: "resolved"}},
				}},
			})
			overlayRequireRejectCode(t, err, policycode.OverlayPromoteConflict.String())
		})
	}
}

func TestLiveMultiFilePartialResolutionPreservesShownHashes(t *testing.T) {
	f, task, w := claimReportFolder(t, "baseline")
	w.writeBytes("main.go", []byte("package worker\n"))
	w.writeBytes("before/child", []byte("worker child\n"))
	f.completeUnsealed(t, task)
	testutil.FailErr(t, "project main", os.WriteFile(filepath.Join(f.source, "main.go"), []byte("package project\n"), 0o644))
	testutil.FailErr(t, "project child", os.WriteFile(filepath.Join(f.source, "before", "child"), []byte("project child\n"), 0o644))

	svc := newMergeServiceForFixture(t, f)
	_, err := svc.PromoteOverlay(t.Context(), "", task.ID, api.PromoteOverlayInput{})
	overlayRequireRejectCode(t, err, policycode.OverlayPromoteConflict.String())

	_, err = svc.PromoteOverlay(t.Context(), "", task.ID, api.PromoteOverlayInput{
		Resolutions: []api.WorkerPromoteResolution{{
			Path:   "main.go",
			Action: api.WorkerPromoteResolutionActionKeepBoth,
			Hunks:  []api.WorkerPromoteHunkResolution{{StartLine: 1, EndLine: 1, Content: "package both"}},
		}},
	})
	overlayRequireRejectCode(t, err, policycode.OverlayPromoteConflict.String())

	res, err := svc.PromoteOverlay(t.Context(), "", task.ID, api.PromoteOverlayInput{
		Resolutions: []api.WorkerPromoteResolution{
			{
				Path:   "main.go",
				Action: api.WorkerPromoteResolutionActionKeepBoth,
				Hunks:  []api.WorkerPromoteHunkResolution{{StartLine: 1, EndLine: 1, Content: "package both"}},
			},
			{
				Path:   "before/child",
				Action: api.WorkerPromoteResolutionActionKeepBoth,
				Hunks:  []api.WorkerPromoteHunkResolution{{StartLine: 1, EndLine: 1, Content: "both child"}},
			},
		},
	})
	testutil.FailErr(t, "land both files after partial resolution", err)
	if res.Status != api.WorkerMergeStatusMerged {
		t.Fatalf("status = %v, want merged", res.Status)
	}
	assertFileHolds(t, filepath.Join(f.source, "main.go"), "package both\n")
	assertFileHolds(t, filepath.Join(f.source, "before", "child"), "both child\n")
}

func TestWholeFileChoicesPreserveUnreadableProjectFile(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses discretionary file permissions")
	}
	choices := readyChoiceUnread.actions()
	if len(choices) != 2 {
		t.Fatalf("unreadable inputs offered %v", choices)
	}
	for _, action := range choices {
		t.Run(string(action), func(t *testing.T) {
			f, task, w := claimReportFolder(t, "baseline")
			const rel = "before/child"
			w.writeBytes(rel, []byte("worker\n"))
			f.completeUnsealed(t, task)
			path := filepath.Join(f.source, rel)
			testutil.FailErr(t, "make project unreadable", os.Chmod(path, 0))
			svc := newMergeServiceForFixture(t, f)
			in := api.PromoteOverlayInput{Resolutions: []api.WorkerPromoteResolution{{Path: rel, Content: "replacement\n"}}}
			_, err := svc.PromoteOverlay(t.Context(), "", task.ID, in)
			var reject *toolrejection.ToolReject
			if !errors.As(err, &reject) || reject.Code != policycode.OverlayPromoteResolutionsRequired {
				t.Fatalf("unexpected refusal %#v", err)
			}
			if entries, _ := reject.Data["unread_file_choices"].([]string); len(entries) != 1 {
				t.Fatalf("unread choices %v", reject.Data)
			}
			in.Resolutions[0] = api.WorkerPromoteResolution{Action: action, Path: rel}
			_, err = svc.PromoteOverlay(t.Context(), "", task.ID, in)
			testutil.FailErr(t, "preserve unreadable file", err)
			testutil.FailErr(t, "read project again", os.Chmod(path, 0600))
			assertFileHolds(t, path, "original\n")
		})
	}
}
