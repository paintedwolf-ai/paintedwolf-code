//go:build unix

package workspace

import (
	"context"
	osexec "os/exec"
	"path/filepath"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/bloblifecycle"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/osprocess"
	"github.com/lycaon/lycaon/internal/testutil"
)

// slowPrograms does not end the programs of a folder before it is let go.
type slowPrograms struct{ asked, proceed chan struct{} }

func (p slowPrograms) SettleProcesses(ctx context.Context, workerID, viewID string, recorded []adapter.ProcessIdentity) (recovery.ProcessSettlementReceipt, error) {
	select {
	case p.asked <- struct{}{}:
	default:
	}
	<-p.proceed
	return recovery.RecordedProcessController{}.SettleProcesses(ctx, workerID, viewID, recorded)
}

func recordCommand(t *testing.T, root string) {
	t.Helper()
	cmd := osexec.Command("/bin/sh", "-c", "exit 0")
	testutil.FailErr(t, "start a command", cmd.Start())
	first, known := osprocess.IncarnationOf(cmd.Process.Pid)
	_ = cmd.Wait()
	if !known {
		t.Fatal("the command has no identity")
	}
	testutil.FailErr(t, "record a command", BranchProcessRecorder(root)(first))
}

// Ending the programs of one folder can take as long as they like. Commands start in
// every folder meanwhile, and nobody else waits for the device.
func TestNobodyWaitsForAnotherFoldersPrograms(t *testing.T) {
	for end, call := range map[string]func(ctx context.Context, state, folder string) error{
		"its programs are ended": func(ctx context.Context, _, folder string) error { return endBranchWriters(ctx, folder) },
		"it is evicted":          func(ctx context.Context, state, folder string) error { return EvictJobTree(ctx, state, folder, nil) },
	} {
		for name, other := range map[string]func(t *testing.T, state, used, another string){
			"a command starts in another folder":  func(t *testing.T, _, _, another string) { recordCommand(t, another) },
			"a command starts in the same folder": func(t *testing.T, _, used, _ string) { recordCommand(t, used) },
			"stored bodies are reclaimed": func(t *testing.T, state, _, _ string) {
				release, ok := bloblifecycle.TryReclaim(state)
				if !ok {
					t.Error("the device is taken")
					return
				}
				release()
			},
		} {
			t.Run(end+"/"+name, func(t *testing.T) {
				manager := newMaterializedManager(t, t.TempDir(), platform.NewSelector(platform.Config{}), nil)
				folder := func(name string) string {
					binding, err := manager.CreateWorkerWorkspace(t.Context(), materializedSource(t), name)
					testutil.FailErr(t, "create a folder", err)
					return filepath.Clean(binding.Root)
				}
				used, another := folder("job-used"), folder("job-another")
				recordCommand(t, used)

				held := slowPrograms{asked: make(chan struct{}, 1), proceed: make(chan struct{})}
				release := sync.OnceFunc(func() { close(held.proceed) })
				before := branchPrograms
				branchPrograms = held
				ended := make(chan struct{})
				go func() { _ = call(t.Context(), manager.placement.stateRoot, used); close(ended) }()
				defer func() { release(); <-ended; branchPrograms = before }()
				testutil.AwaitClosed(t, "the end of its programs begins", held.asked)

				done := make(chan struct{})
				go func() { defer close(done); other(t, manager.placement.stateRoot, used, another) }()
				testutil.AwaitClosed(t, name, done)
			})
		}
	}
}

// endsTwice lets somebody else end the same programs while they are being ended.
type endsTwice struct{ meanwhile func() }

func (p endsTwice) SettleProcesses(ctx context.Context, workerID, viewID string, recorded []adapter.ProcessIdentity) (recovery.ProcessSettlementReceipt, error) {
	branchPrograms = recovery.RecordedProcessController{}
	p.meanwhile()
	return branchPrograms.SettleProcesses(ctx, workerID, viewID, recorded)
}

// Two may end the programs of one folder at once. Both have ended them.
func TestAnEndThatSomebodyElseFinishedFirstIsFinished(t *testing.T) {
	manager := newMaterializedManager(t, t.TempDir(), platform.NewSelector(platform.Config{}), nil)
	binding, err := manager.CreateWorkerWorkspace(t.Context(), materializedSource(t), "job-ended-twice")
	testutil.FailErr(t, "create a folder", err)
	recordCommand(t, binding.Root)
	defer func(before recovery.ProcessController) { branchPrograms = before }(branchPrograms)
	branchPrograms = endsTwice{meanwhile: func() {
		testutil.FailErr(t, "end the programs first", endBranchWriters(t.Context(), binding.Root))
	}}
	testutil.FailErr(t, "end the programs second", endBranchWriters(t.Context(), binding.Root))
	if manager.ProgramsLeft(binding.Root) {
		t.Error("a program is left although both have ended them")
	}
}
