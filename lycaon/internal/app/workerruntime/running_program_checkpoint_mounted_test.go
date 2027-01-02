//go:build darwin || linux

package workerruntime

import (
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/confine/admissiontest"
	execpkg "github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/adaptertest"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/internal/workspace"
)

// countingProgram writes one number to a, then to b, then commits both, over and over.
const countingProgram = `n=0
while [ ! -e "$1/stop" ]; do
	n=$((n+1))
	echo $n > a.next && mv a.next a && echo $n > b.next && mv b.next b || exit 1
	git add a b && git -c user.name=W -c user.email=w@example.com commit -q -m "$n" || exit 1
	touch "$1/started"
done`

// A checkpoint is the worker's folder at one moment, whatever a program that still runs does: it holds
// no later step of the program without the earlier ones, in the files and in Git.
func TestACheckpointOfARunningProgramIsOneMoment(t *testing.T) {
	host := newRealEngineHost()
	host.requireAvailable(t)
	admissiontest.Enable(t)
	ctx := t.Context()
	f := newEngineFixture(t)
	t.Setenv("LYCAON_CONFIG_DIR", f.stateRoot)
	gittest.InitCommit(t, f.project, "source")
	selector := workspace.HostSelector()
	selector.BudgetFor = adaptertest.ZeroBudget
	coord, err := newWorkerRecovery(f.stateRoot, f.git)
	testutil.FailErr(t, "open recovery", err)
	f.engine.Recovery = coord
	f.bindWorkspace(selector)
	_, err = f.engine.Workspace.RecoverWorkerViews(ctx)
	testutil.FailErr(t, "recover", err)
	root := f.claimDefaultWorker().WorkspaceRoot
	t.Cleanup(func() { host.detach(root) })

	signals := t.TempDir()
	ended := make(chan string, 1)
	go func() {
		out, code, err := execpkg.Run(ctx, "/bin/sh", []string{"-c", countingProgram, "count", signals},
			execpkg.ExecOpts{Launch: execpkg.HostLaunch("counting program"), Dir: root, NoTimeout: true})
		if err != nil || code != 0 {
			ended <- string(out) + " exit " + strconv.Itoa(code)
			return
		}
		ended <- ""
	}()
	stop := func() string {
		_ = os.WriteFile(filepath.Join(signals, "stop"), nil, 0o600)
		return <-ended
	}
	for {
		if _, err := os.Stat(filepath.Join(signals, "started")); err == nil {
			break
		}
		select {
		case failure := <-ended:
			t.Fatalf("the program ended early: %s", failure)
		default:
			runtime.Gosched()
		}
	}

	var ids []string
	for range 10 {
		id, err := workspace.PublishBranchCheckpoint(ctx, f.stateRoot, root)
		if err != nil {
			stop()
			t.Fatalf("checkpoint beside a running program: %v", err)
		}
		ids = append(ids, id)
	}
	if failure := stop(); failure != "" {
		t.Fatalf("the program failed: %s", failure)
	}

	store := coord.CheckpointStore()
	var moments []string
	for _, id := range ids {
		manifest, err := store.LoadManifest(id)
		testutil.FailErr(t, "load "+id, err)
		commit := manifest.PrivateGit.Refs[manifest.PrivateGit.HeadRef]
		objects := checkpoint.CheckpointGitObjectsDir(store.RootDir(), id, "")
		testutil.FailErr(t, "show the checkpoint's objects to Git", os.WriteFile(
			filepath.Join(f.project, ".git", "objects", "info", "alternates"), []byte(objects+"\n"), 0o600))
		number := func(what, text string) int {
			n, err := strconv.Atoi(strings.TrimSpace(text))
			testutil.FailErr(t, what, err)
			return n
		}
		file := func(rel string) int {
			raw, err := store.ReadEntryContent(id, layeredfs.QualifiedPath{RootID: manifest.SelectedRoots[0].ID, Rel: rel})
			testutil.FailErr(t, "read "+rel, err)
			return number(rel, string(raw))
		}
		a, b := file("a"), file("b")
		committed := number("commit", gittest.Run(t, f.project, "log", "-1", "--format=%s", commit))
		if inCommit := number("a of the commit", gittest.Run(t, f.project, "show", commit+":a")); inCommit != committed {
			t.Errorf("commit %d holds %d", committed, inCommit)
		}
		moment := strconv.Itoa(a) + "/" + strconv.Itoa(b) + "/" + strconv.Itoa(committed)
		moments = append(moments, moment)
		if a-b != 0 && a-b != 1 || b-committed != 0 && b-committed != 1 || a-committed > 1 {
			t.Errorf("checkpoint %s is no moment of the program: a/b/commit = %s", id, moment)
		}
	}
	t.Logf("a/b/commit of each checkpoint: %s", strings.Join(moments, " "))
}
