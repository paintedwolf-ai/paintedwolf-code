package native

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/agentpolicy"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
)

type memoryOperations map[string]pythondocuments.OperationRecord

func (m memoryOperations) LoadOperation(_ context.Context, id string) (pythondocuments.OperationRecord, bool, error) {
	rec, ok := m[id]
	return rec, ok, nil
}

func (m memoryOperations) SaveOperation(_ context.Context, rec pythondocuments.OperationRecord) error {
	m[rec.OperationID] = rec
	return nil
}

// A change refused before it touches the disk is known not to have happened,
// so the same step can run later.
func TestPythonMutationRefusedBeforeItsEffectCanRunLater(t *testing.T) {
	target := func(rel string) pythonruntime.CanonicalTarget {
		return pythonruntime.CanonicalTarget{RootID: "r1", RelPath: rel}
	}
	disk := func(content string) pythondocuments.DocumentRevision {
		return pythondocuments.DocumentRevision{RootID: "r1", DiskSHA256: pythondocuments.SHA256Hex([]byte(content))}
	}
	absent := pythondocuments.DocumentRevision{RootID: "r1", Absent: true}
	for _, tc := range []struct {
		name          string
		apply         func(context.Context, *PythonMutationDoor) error
		gone, present string
	}{
		{"delete", func(ctx context.Context, d *PythonMutationDoor) error {
			_, err := d.RemovePath(ctx, pythondocuments.PublishDeleteRequest{OperationID: "op", Target: target("a.txt"), BaseRevision: disk("a")})
			return err
		}, "a.txt", ""},
		{"move", func(ctx context.Context, d *PythonMutationDoor) error {
			_, err := d.RenamePath(ctx, pythondocuments.PublishMoveRequest{OperationID: "op", Source: target("a.txt"), Target: target("b.txt"), SourceBaseRevision: disk("a"), TargetBaseRevision: absent})
			return err
		}, "a.txt", "b.txt"},
		{"new folder", func(ctx context.Context, d *PythonMutationDoor) error {
			_, err := d.MkdirPath(ctx, pythondocuments.PublishMkdirRequest{OperationID: "op", Target: target("folder")})
			return err
		}, "", "folder"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			testutil.FailErr(t, "seed file", os.WriteFile(filepath.Join(dir, "a.txt"), []byte("a"), 0o600))
			refusal := errors.New("not now")
			policy := refusal
			ctx := tools.WithAgentPolicy(t.Context(), func(context.Context, []agentpolicy.Target) error { return policy })
			tctx := provenanceCtx(dir, &fakeSourceLedger{})
			door := NewPythonMutationDoor(tctx, []pythondocuments.HostRootConfig{{ID: "r1", Dir: dir}})
			operations := memoryOperations{}
			door.SetOperationLedger(operations)

			if err := tc.apply(ctx, door); !errors.Is(err, refusal) {
				t.Fatalf("first attempt = %v, want the refusal", err)
			}
			if got := operations["op"].Status; got != pythondocuments.OperationNotApplied {
				t.Fatalf("recorded status %q, want %q", got, pythondocuments.OperationNotApplied)
			}
			policy = nil
			testutil.FailErr(t, "second attempt", tc.apply(ctx, door))
			if got := operations["op"].Status; got != pythondocuments.OperationCommitted {
				t.Fatalf("recorded status %q, want %q", got, pythondocuments.OperationCommitted)
			}
			for name, want := range map[string]bool{tc.gone: false, tc.present: true} {
				if name == "" {
					continue
				}
				if _, err := os.Lstat(filepath.Join(dir, name)); (err == nil) != want {
					t.Fatalf("%s exists = %t, want %t", name, err == nil, want)
				}
			}
		})
	}
}
