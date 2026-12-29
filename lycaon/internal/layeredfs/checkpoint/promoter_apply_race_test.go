package checkpoint

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestApplyCheckpointRefusesSaveBetweenCheckAndRecord(t *testing.T) {
	ctx := t.Context()
	primary := seedProject(t, map[string]string{
		"a.txt": "base-a\n",
		"b.txt": "base-b\n",
	})
	store, err := NewStore(filepath.Join(t.TempDir(), "store"))
	testutil.FailErr(t, "new store", err)
	core, err := layeredfs.New(layeredfs.Config{
		ViewID:     "view-save-before-record",
		BackingDir: t.TempDir(),
		Roots:      []layeredfs.RootSpec{{ID: "primary", TrunkPath: primary, IsPrimary: true}},
	})
	testutil.FailErr(t, "new core", err)
	t.Cleanup(func() { _ = core.ReleaseView() })
	_, err = core.WriteFile(layeredfs.QualifiedPath{RootID: "primary", Rel: "a.txt"}, []byte("worker-a\n"), 0o644)
	testutil.FailErr(t, "write a.txt", err)
	_, err = core.WriteFile(layeredfs.QualifiedPath{RootID: "primary", Rel: "b.txt"}, []byte("worker-b\n"), 0o644)
	testutil.FailErr(t, "write b.txt", err)
	pub, err := NewPublisher(PublisherConfig{
		WorkerID: "w1", TaskID: "t1", ProjectID: "p1", SourceGeneration: "g1", Core: core, Store: store,
	})
	testutil.FailErr(t, "new publisher", err)
	_, err = pub.Publish(ctx, PublishRequest{CheckpointID: "cp-save-before-record", Trigger: TriggerWorkerCompletion})
	testutil.FailErr(t, "publish", err)

	promoter, err := NewPromoter(PromoterConfig{
		Store: store, TargetRoots: map[string]string{"primary": primary}, PrimaryRoot: "primary",
	})
	testutil.FailErr(t, "new promoter", err)
	preview, err := promoter.Preview(ctx, PreviewRequest{
		CheckpointID: "cp-save-before-record", ExpectedWorkerID: "w1", ExpectedProjectID: "p1",
	})
	testutil.FailErr(t, "preview", err)

	savedA := false
	txn, err := BeginTransaction(TransactionConfig{
		Dir: filepath.Join(t.TempDir(), "tx"),
		ID:  "tx-save-before-record",
		Reached: func(step TransactionStep, _ string) error {
			if step == StepRecordingTargets && !savedA {
				savedA = true
				return os.WriteFile(filepath.Join(primary, "a.txt"), []byte("user-saved-a\n"), 0o644)
			}
			return nil
		},
	})
	testutil.FailErr(t, "begin transaction", err)

	_, err = txn.ApplyCheckpoint(ctx, promoter, ApplyRequest{Preview: preview})
	if !errors.Is(err, ErrStalePreviewTargetChanged) {
		t.Fatalf("ApplyCheckpoint err = %v, want ErrStalePreviewTargetChanged", err)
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
