package command_test

import (
	"fmt"
	"io/fs"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools/native/command"
)

const roomLimit = int64(8 << 20)

// A session that prints several times what it may keep still runs its next
// command, also after the engine restarted, and never keeps more than that.
func TestCommandOutputNeverBlocksTheNextCommand(t *testing.T) {
	f := programtest.New(t, programtest.Options{})
	command.LimitSessionSpill(f.Runtime, f.Session, roomLimit)
	printed := int64(0)
	for i := range 40 {
		if i == 20 {
			restartRuntime(f)
			command.LimitSessionSpill(f.Runtime, f.Session, roomLimit)
		}
		// Every run prints different text, so no stored body is shared.
		out, err := f.Call(t, t.Context(), fmt.Sprintf("external -- /usr/bin/seq %d %d", 1000000+i, 1100000+i))
		if err != nil {
			t.Fatalf("command %d after %d printed bytes: %v", i, printed, err)
		}
		result := decodeOutcome(t, out)
		if result.State != "completed" || result.Refusal != nil || result.OutputLimit != nil {
			t.Fatalf("command %d after %d printed bytes: state=%s refusal=%+v limit=%+v", i, printed, result.State, result.Refusal, result.OutputLimit)
		}
		for _, window := range result.Outputs {
			printed += window.TotalBytes
		}
		if held := treeBytes(t, f.Runtime.Blobs.Root) + treeBytes(t, f.OutputDir); held > roomLimit {
			t.Errorf("command %d leaves %d bytes on disk, limit %d", i, held, roomLimit)
		}
	}
	if printed < 3*roomLimit {
		t.Fatalf("printed only %d bytes", printed)
	}
}

func restartRuntime(f *programtest.Fixture) {
	before := f.Runtime
	f.Runtime = &command.ProgramRuntime{
		Executor: before.Executor, Registry: before.Registry, Recorder: before.Recorder, Blobs: before.Blobs, Projector: before.Projector,
		Boundary: before.Boundary, Progress: before.Progress, Supervisor: before.Supervisor, Evaluate: before.Evaluate, Sessions: before.Sessions,
		Ports: before.Ports, Provenance: before.Provenance, SourceObserver: before.SourceObserver, Owners: before.Owners,
	}
}

func treeBytes(t *testing.T, root string) int64 {
	t.Helper()
	var total int64
	testutil.FailErr(t, "measure kept output", filepath.WalkDir(root, func(_ string, entry fs.DirEntry, err error) error {
		if err != nil || !entry.Type().IsRegular() {
			return err
		}
		info, err := entry.Info()
		if err == nil {
			total += info.Size()
		}
		return err
	}))
	return total
}
