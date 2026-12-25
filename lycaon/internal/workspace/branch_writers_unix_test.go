//go:build unix

package workspace

import (
	"context"
	"os"
	osexec "os/exec"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/bloblifecycle"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
	"github.com/lycaon/lycaon/internal/osprocess"
	"github.com/lycaon/lycaon/internal/testutil"
)

func recordedCommand(t *testing.T, root, script string, env ...string) *osexec.Cmd {
	t.Helper()
	cmd := osexec.Command("/bin/sh", "-c", script)
	cmd.Env = append(os.Environ(), env...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	testutil.FailErr(t, "start a command", cmd.Start())
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	first, known := osprocess.IncarnationOf(cmd.Process.Pid)
	if !known {
		t.Fatal("the command has no identity")
	}
	testutil.FailErr(t, "record a command", recordBranchWriter(root, adapter.IdentityOf(first)))
	return cmd
}

// Ending the programs of one folder can take as long as they like. Commands start in
// every folder meanwhile, and nobody else waits for the device.
func TestNobodyWaitsForAnotherFoldersPrograms(t *testing.T) {
	for end, call := range map[string]func(context.Context, string) error{
		"its programs are ended": endBranchWriters, "it is evicted": EvictJobTree,
	} {
		for name, other := range map[string]func(t *testing.T, used, another string){
			"a command starts in another folder":  func(t *testing.T, _, another string) { recordedCommand(t, another, "exit 0") },
			"a command starts in the same folder": func(t *testing.T, used, _ string) { recordedCommand(t, used, "exit 0") },
			"somebody needs the device": func(_ *testing.T, used, _ string) {
				device := bloblifecycle.ForDevice(branchLifecycleDataDir(used))
				device.Lock()
				defer device.Unlock()
			},
		} {
			t.Run(end+"/"+name, func(t *testing.T) {
				manager := newMaterializedManager(t, t.TempDir(), platform.NewSelector(platform.Config{}), nil)
				folder := func(jobID string) string {
					binding, err := manager.CreateWorkerWorkspace(t.Context(), materializedSource(t), jobID)
					testutil.FailErr(t, "create a folder", err)
					return filepath.Clean(binding.Root)
				}
				used, another := folder("job-used"), folder("job-another")
				signals := t.TempDir()
				ready, asked := filepath.Join(signals, "ready"), filepath.Join(signals, "asked")
				stubborn := recordedCommand(t, used, `trap ': > "$ASKED"' TERM; : > "$READY"; while :; do sleep 0.01; done`, "READY="+ready, "ASKED="+asked)
				exists := func(path string) func() bool {
					return func() bool { _, err := os.Stat(path); return err == nil }
				}
				testutil.WaitFor(t, "the program is at work", exists(ready))

				ended := make(chan struct{})
				go func() { _ = stubborn.Wait() }()
				go func() { _ = call(t.Context(), used); close(ended) }()
				testutil.WaitFor(t, "the program is asked to end", exists(asked))
				other(t, used, another)
				select {
				case <-ended:
					t.Error("it had to wait until the program had ended")
				default:
				}
				testutil.AwaitClosed(t, "the folder's programs end", ended)
			})
		}
	}
}
