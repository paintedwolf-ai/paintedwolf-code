package recovery_test

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestCollectGarbageReportsCyclicCheckpointParentChain(t *testing.T) {
	t.Parallel()
	fx := newRecoveryFixture(t)

	writeManifest := func(id, parent string) {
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
			ParentCheckpoints: []string{parent},
			CreatedAt:         time.Now().UTC(),
		})
		testutil.FailErr(t, "marshal "+id, err)
		testutil.FailErr(t, "write "+id, os.WriteFile(filepath.Join(dir, "manifest.json"), raw, 0o600))
	}
	writeManifest("cp-ring-a", "cp-ring-b")
	writeManifest("cp-ring-b", "cp-ring-a")

	_, err := fx.coord.CollectGarbage(t.Context())
	if !errors.Is(err, recovery.ErrCorruptRecoveryMetadata) {
		t.Fatalf("CollectGarbage on cyclic checkpoints err = %v, want ErrCorruptRecoveryMetadata", err)
	}
}
