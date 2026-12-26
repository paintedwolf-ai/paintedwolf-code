//go:build darwin || linux

package workerruntime

import (
	"bytes"
	"context"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/branchretention"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/session/chats"
	"github.com/lycaon/lycaon/internal/session/promptstate"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

func costVolume(t *testing.T) string {
	if runtime.GOOS == "linux" {
		u, err := user.Current()
		testutil.FailErr(t, "current user", err)
		root, err := os.MkdirTemp(u.HomeDir, ".worker-cost-")
		testutil.FailErr(t, "private disk folder", err)
		t.Cleanup(func() {
			fseffect.ReleaseCachedParents(root)
			testutil.FailErr(t, "clean fixture", os.RemoveAll(root))
			t.Log("removed", root)
		})
		var s syscall.Statfs_t
		testutil.FailErr(t, "check ext4", syscall.Statfs(root, &s))
		if s.Type != 0xef53 {
			t.Fatalf("expected ext4, got %x", s.Type)
		}
		testutil.FailErr(t, "exclude tracker", os.WriteFile(filepath.Join(root, ".trackerignore"), nil, 0o600))
		return root
	}
	base, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve private temp", err)
	image := filepath.Join(base, "workers.sparseimage")
	mount, err := os.MkdirTemp("", "workers-disk-")
	testutil.FailErr(t, "mountpoint", err)
	mount, err = filepath.EvalSymlinks(mount)
	testutil.FailErr(t, "resolve mount", err)
	t.Cleanup(func() {
		err := os.Remove(mount)
		if !os.IsNotExist(err) {
			testutil.FailErr(t, "remove empty mountpoint", err)
		}
	})
	hdi := func(args ...string) {
		out, err := exec.Command("/usr/bin/hdiutil", args...).CombinedOutput()
		if err != nil {
			t.Fatalf("image %v: %v %s", args, err, out)
		}
	}
	hdi("create", "-size", "4g", "-type", "SPARSE", "-fs", "APFS", "-volname", filepath.Base(mount), "-quiet", image)
	hdi("attach", image, "-nobrowse", "-owners", "on", "-mountpoint", mount, "-quiet")
	t.Cleanup(func() {
		fseffect.ReleaseCachedParents(mount)
		hdi("detach", mount, "-quiet")
		t.Log("detached", mount)
	})
	testutil.FailErr(t, "exclude index", os.WriteFile(filepath.Join(mount, ".metadata_never_index"), nil, 0o600))
	return mount
}

func costSource(i int) []byte {
	var data strings.Builder
	fmt.Fprintf(&data, "package p%02d\n", i/64)
	for j := 0; data.Len() < 16384; j++ {
		fmt.Fprintf(&data, "// module %04d item %04d: this is a deterministic line of project source.\n", i, j)
	}
	return []byte(data.String()[:16383] + "\n")
}

func costRel(i int) string { return fmt.Sprintf("p%02d/f%04d.go", i/64, i) }

func costSample(t *testing.T, disk, root, phase string) int64 {
	var logical, allocated, count int64
	var base syscall.Stat_t
	testutil.FailErr(t, "disk device", syscall.Stat(disk, &base))
	seen := map[uint64]bool{}
	testutil.FailErr(t, "count fixture", filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		st := info.Sys().(*syscall.Stat_t)
		if st.Dev != base.Dev {
			return fmt.Errorf("unexpected volume at %s", p)
		}
		if !seen[st.Ino] {
			count++
			seen[st.Ino] = true
			allocated += st.Blocks * 512
			if info.Mode().IsRegular() {
				logical += info.Size()
			}
		}
		return nil
	}))
	var s syscall.Statfs_t
	testutil.FailErr(t, "read volume", syscall.Statfs(disk, &s))
	used := int64(s.Blocks-s.Bfree) * int64(s.Bsize)
	physical := allocated
	if runtime.GOOS == "darwin" {
		physical = used
	}
	t.Logf("SAMPLE %s filesDirs=%d logical=%d inodeAllocation=%d usedVolume=%d block=%d physical=%d", phase, count, logical, allocated, used, s.Bsize, physical)
	return physical
}

type costBranch struct {
	root, store, id string
	index           int
}

func (b costBranch) verify(t *testing.T) {
	s, err := checkpoint.NewStore(b.store)
	testutil.FailErr(t, "open checkpoint", err)
	m, err := s.LoadManifest(b.id)
	testutil.FailErr(t, "read checkpoint", err)
	if len(m.Entries) != 1 || m.Entries[0].Path.Rel != costRel(b.index) {
		t.Fatalf("unexpected changes: %d", len(m.Entries))
	}
	q := m.Entries[0].Path
	old, err := s.ReadBaseContent(b.id, q)
	testutil.FailErr(t, "read base", err)
	newBody, err := s.ReadEntryContent(b.id, q)
	testutil.FailErr(t, "read change", err)
	if !bytes.Equal(old, costSource(b.index)) || !bytes.Equal(newBody, costChange(b.index)) {
		t.Fatalf("bad content for %s", q.Rel)
	}
}

func costChange(i int) []byte {
	return append(costSource(i), []byte(fmt.Sprintf("// worker %02d\n", i))...)
}

func TestRetainedWorkerDisk(t *testing.T) {
	ctx := t.Context()
	disk := costVolume(t)
	root := filepath.Join(disk, "fixture.noindex")
	project := filepath.Join(root, "project")
	state := filepath.Join(root, "state")
	t.Log("isolated", root)
	testutil.FailErr(t, "mkdir state", os.MkdirAll(state, 0o700))
	if runtime.GOOS == "darwin" {
		out, err := exec.Command("/usr/bin/tmutil", "addexclusion", root).CombinedOutput()
		if err != nil {
			t.Fatalf("exclude private fixture %v: %s", err, out)
		}
	}
	empty := costSample(t, disk, root, "empty")
	for i := range 4096 {
		name := filepath.Join(project, costRel(i))
		if i%64 == 0 {
			testutil.FailErr(t, "source directory", os.MkdirAll(filepath.Dir(name), 0o700))
		}
		testutil.FailErr(t, "write source", os.WriteFile(name, costSource(i), 0o644))
	}
	gittest.InitCommit(t, project, "Initial project")
	gittest.Run(t, project, "repack", "-ad")
	seeded := costSample(t, disk, root, "project")
	database := testdbfixture.OpenPath(t, filepath.Join(state, "store.db"))
	testdbseed.InsertProjectRootWithID(t, database, testdbseed.DefaultProjectID, "root-id", project)
	branches := enginepaths.WorkerBranchesRootUnder(state)
	testdbseed.InsertSession(t, database, "parent", testdbseed.DefaultProjectID)
	f := &engineFixture{
		t: t, database: database, project: project, stateRoot: state, dataRoot: state,
		selector: workspace.HostSelector(), script: &connectionScript{disposition: adapter.ConnectionAbsent},
	}
	engine := f.boot()
	queue := engine.Queue
	warm := costSample(t, disk, root, "zero")
	var kept []costBranch
	seen := map[string]bool{}
	for i := range 10 {
		id, err := queue.Enqueue(ctx, api.WorkerTask{ParentSessionID: "parent", ProjectID: testdbseed.DefaultProjectID, WorkspacePath: project, WorkspaceRootID: "root-id", Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"."}}, AgentType: "implementer", Prompt: "edit", Brief: "edit"})
		testutil.FailErr(t, "enqueue", err)
		next, err := queue.ClaimNext(ctx, worker.ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "fixture", ExecutionTarget: api.ExecutionTargetLocal})
		testutil.FailErr(t, "claim", err)
		if next == nil || next.ID != id {
			t.Fatal("wrong claim")
		}
		task, err := queue.Branches.ClaimWorkerBranch(ctx, id)
		testutil.FailErr(t, "branch", err)
		task.ClaimToken = next.ClaimToken
		path := task.WorkspaceRoot
		if path != enginepaths.JobBranchDir(branches, project, id) {
			t.Fatalf("outside fixture: %q", path)
		}
		meta, err := workspace.LoadJobMeta(enginepaths.MetaDirForBranchRoot(path))
		testutil.FailErr(t, "metadata", err)
		t.Logf("CHOICE %d provider=%s kind=%s reason=%s cost=%+v copiedBytes=%d", i, meta.AdapterID, meta.PreparationKind, meta.SelectionReason, meta.DeclaredCost, meta.CopiedBytes)
		if meta.PreparationKind != adapter.PreparationMaterialized || !meta.SnapshotComplete {
			t.Fatal("expected a complete materialized worker")
		}
		testutil.FailErr(t, "edit", os.WriteFile(filepath.Join(path, costRel(i)), costChange(i), 0o644))
		if won, err := queue.Complete(ctx, task, api.WorkerResult{Status: "complete"}); err != nil || !won {
			t.Fatalf("complete %v: %v", won, err)
		}
		storeDir, cid, ok := workspace.BranchCheckpoint(path)
		if !ok || cid == "" || seen[cid] || !strings.HasPrefix(storeDir, state+string(os.PathSeparator)) {
			t.Fatalf("checkpoint %q %q", storeDir, cid)
		}
		seen[cid] = true
		b := costBranch{path, storeDir, cid, i}
		b.verify(t)
		kept = append(kept, b)
		if i == 0 || i == 4 {
			costSample(t, disk, root, fmt.Sprintf("published-%d", i+1))
		}
	}
	jobs, err := queue.Branches.ListBranchJobs(ctx)
	testutil.FailErr(t, "list workers", err)
	if len(jobs) != len(kept) {
		t.Fatalf("worker count %d", len(jobs))
	}
	for _, j := range jobs {
		if !j.Sealed {
			t.Fatalf("worker %s not sealed", j.ID)
		}
	}
	for _, b := range kept {
		raw, err := os.ReadFile(filepath.Join(b.root, costRel(b.index)))
		testutil.FailErr(t, "read retained edit", err)
		if !bytes.Equal(raw, costChange(b.index)) {
			t.Fatal("worker edit missing")
		}
	}
	retained := costSample(t, disk, root, "published-10")
	for _, j := range jobs {
		row, err := db.New(database).GetWorkerJob(ctx, j.ID)
		testutil.FailErr(t, "lookup", err)
		if !row.ParentSessionID.Valid || row.ParentSessionID.String != "parent" {
			t.Fatalf("missing original chat for %s", j.ID)
		}
	}
	service := chats.New(store.NewSQL(database).Sessions, nil, &promptstate.MutexRegistry{}, nil, nil, chats.Lifecycle{})
	service.SetWorkers(engine.Cancel)
	testutil.FailErr(t, "delete chat", service.Delete(ctx, "parent"))
	after := costSample(t, disk, root, "after-delete")
	r := f.boot()
	report, err := branchretention.ReclaimSealed(ctx, branchretention.Deps{
		BranchRoot: r.BranchRoot, Evict: r.Queue.Branches.EvictBranch,
		Jobs: func(ctx context.Context) (map[string]branchretention.JobState, error) {
			jobs, err := r.Queue.Branches.ListBranchJobs(ctx)
			if err != nil {
				return nil, err
			}
			if len(jobs) != 10 {
				t.Fatalf("after deletion: %d workers", len(jobs))
			}
			m := map[string]branchretention.JobState{}
			for _, j := range jobs {
				row, err := db.New(database).GetWorkerJob(ctx, j.ID)
				testutil.FailErr(t, "after delete", err)
				if !j.Sealed || row.ParentSessionID.Valid {
					t.Fatalf("unsealed or linked to chat: %s", j.ID)
				}
				m[j.ID] = branchretention.JobState{Sealed: j.Sealed}
			}
			return m, nil
		},
	})
	testutil.FailErr(t, "clear retained workers", err)
	if report.Skipped != 10 || report.ReclaimedBytes != 0 {
		t.Fatalf("clear: %+v", report)
	}
	for _, b := range kept {
		b.verify(t)
		raw, err := os.ReadFile(filepath.Join(project, costRel(b.index)))
		testutil.FailErr(t, "read original", err)
		if !bytes.Equal(raw, costSource(b.index)) {
			t.Fatal("project changed")
		}
		raw, err = os.ReadFile(filepath.Join(b.root, costRel(b.index)))
		testutil.FailErr(t, "read after delete", err)
		if !bytes.Equal(raw, costChange(b.index)) {
			t.Fatal("lost published edit")
		}
	}
	remaining := costSample(t, disk, root, "after-clear")
	// Measure the branch storage separately during teardown of this disposable volume.
	fseffect.ReleaseCachedParents(branches)
	testutil.FailErr(t, "remove fixture branches", os.RemoveAll(branches))
	for _, b := range kept {
		b.verify(t)
	}
	rest := costSample(t, disk, root, "without-branches")
	t.Logf("COST project=%d baseline=%d ten=%d deleted=%d cleared=%d branches=%d remaining=%d inventory=%d checked=%d old=%d new=%d", seeded-empty, warm-empty, retained-warm, after-warm, remaining-warm, remaining-rest, rest-warm, report.AllocatedBytes, len(kept), len(costSource(0)), len(costChange(0)))
}
