package recovery_test

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/testutil"
)

func writeParentedCheckpoint(t *testing.T, fx *recoveryFixture, id string, parents ...string) {
	t.Helper()
	dir := filepath.Join(fx.cpStore.RootDir(), "checkpoints", id)
	testutil.FailErr(t, "mkdir "+id, os.MkdirAll(dir, 0o700))
	raw, err := json.Marshal(checkpoint.Manifest{
		CheckpointID:      id,
		FormatVersion:     checkpoint.FormatVersion,
		WorkerID:          "w-ring",
		TaskID:            "t-ring",
		ProjectID:         "p-ring",
		SourceGeneration:  "g-ring",
		ParentCheckpoints: parents,
		CreatedAt:         time.Now().UTC(),
	})
	testutil.FailErr(t, "marshal "+id, err)
	testutil.FailErr(t, "write "+id, os.WriteFile(filepath.Join(dir, "manifest.json"), raw, 0o600))
}

func TestCollectGarbageReportsCyclicCheckpointParentChain(t *testing.T) {
	t.Parallel()
	fx := newRecoveryFixture(t)
	writeParentedCheckpoint(t, fx, "cp-ring-a", "cp-ring-b")
	writeParentedCheckpoint(t, fx, "cp-ring-b", "cp-ring-a")

	_, err := fx.coord.CollectGarbage(t.Context())
	if !errors.Is(err, recovery.ErrCorruptRecoveryMetadata) {
		t.Fatalf("CollectGarbage on cyclic checkpoints err = %v, want ErrCorruptRecoveryMetadata", err)
	}
}

// A checkpoint that cannot be removed keeps its parents. Its error is reported as it is, not as
// damaged metadata.
func TestCollectGarbageKeepsParentsOfACheckpointItCannotRemove(t *testing.T) {
	t.Parallel()
	fx := newRecoveryFixture(t)
	writeParentedCheckpoint(t, fx, "cp-parent")
	writeParentedCheckpoint(t, fx, "cp-child", "cp-parent")
	// The folder in the place of the retention record is not empty, so the removal stops there.
	blocker := filepath.Join(fx.cpStore.RootDir(), "retention", "cp-child.json", "held")
	testutil.FailErr(t, "block the removal", os.MkdirAll(blocker, 0o700))

	report, err := fx.coord.CollectGarbage(t.Context())
	if err == nil || errors.Is(err, recovery.ErrCorruptRecoveryMetadata) {
		t.Fatalf("CollectGarbage err = %v, want the removal error alone", err)
	}
	if slices.Contains(report.CollectedCheckpoints, "cp-parent") {
		t.Fatalf("collected %v, parent removed before its child", report.CollectedCheckpoints)
	}

	testutil.FailErr(t, "unblock the removal", os.RemoveAll(filepath.Dir(blocker)))
	report, err = fx.coord.CollectGarbage(t.Context())
	testutil.FailErr(t, "collect again", err)
	if !slices.Contains(report.CollectedCheckpoints, "cp-parent") {
		t.Fatalf("collected %v, want the parent on the next run", report.CollectedCheckpoints)
	}
}
