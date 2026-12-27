package worker

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestPromoteTransactionRefusesSaveBetweenCheckAndRecord(t *testing.T) {
	ctx := t.Context()
	primary := t.TempDir()
	testutil.FailErr(t, "seed a.txt", os.WriteFile(filepath.Join(primary, "a.txt"), []byte("base-a\n"), 0o644))
	testutil.FailErr(t, "seed b.txt", os.WriteFile(filepath.Join(primary, "b.txt"), []byte("base-b\n"), 0o644))

	task := &api.WorkerTask{
		ID:              "job-n826-live",
		WorkspaceRootID: "primary",
		WorkspacePath:   primary,
	}
	promote := PromoteRoots{
		Roots: []projectroot.RootRef{{ID: "primary", Label: "primary", Path: primary, IsPrimary: true}},
	}
	plans := []promoteMutation{
		{
			path:           "a.txt",
			rootID:         "primary",
			original:       []byte("base-a\n"),
			originalExists: true,
			originalMode:   0o644,
			target:         []byte("worker-a\n"),
			targetExists:   true,
		},
		{
			path:           "b.txt",
			rootID:         "primary",
			original:       []byte("base-b\n"),
			originalExists: true,
			originalMode:   0o644,
			target:         []byte("worker-b\n"),
			targetExists:   true,
		},
	}

	savedA := false
	tx, err := beginPromoteTransactionWith(t.TempDir(), task.ID, plans, checkpoint.TransactionConfig{
		Reached: func(step checkpoint.TransactionStep, _ string) error {
			if step == checkpoint.StepRecordingTargets && !savedA {
				savedA = true
				return os.WriteFile(filepath.Join(primary, "a.txt"), []byte("user-saved-a\n"), 0o644)
			}
			return nil
		},
	})
	testutil.FailErr(t, "begin promote transaction", err)

	if err := tx.apply(ctx, promote, task); err == nil {
		t.Fatal("expected promoteTransaction.apply to refuse save made before recording")
	}
	if !savedA {
		t.Fatal("expected StepRecordingTargets hook to fire")
	}
	gotA, err := os.ReadFile(filepath.Join(primary, "a.txt"))
	testutil.FailErr(t, "read a.txt", err)
	if string(gotA) != "user-saved-a\n" {
		t.Fatalf("a.txt = %q, want %q", gotA, "user-saved-a\n")
	}
	gotB, err := os.ReadFile(filepath.Join(primary, "b.txt"))
	testutil.FailErr(t, "read b.txt", err)
	if string(gotB) != "base-b\n" {
		t.Fatalf("b.txt = %q, want %q", gotB, "base-b\n")
	}
}
