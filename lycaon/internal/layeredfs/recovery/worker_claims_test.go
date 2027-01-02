package recovery_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/testutil"
)

// A damaged claim holds its own journal for another settlement, while an
// independent worker can still disconnect and release its checkpoint.
func TestClaimDamageStaysWithItsWorker(t *testing.T) {
	fx := newRecoveryFixture(t)
	ctx := t.Context()
	for _, worker := range []string{"held", "independent"} {
		publishCollectedWorker(t, fx, collectedWorker{name: worker, files: map[string]string{"app.go": worker}})
	}
	journal, err := fx.coord.LoadWorkerJournal("independent")
	testutil.FailErr(t, "read independent journal", err)
	journal.BackingDir = fx.prepareRequest(journal.ViewID).BackingDir
	testutil.FailErr(t, "keep disconnected storage", fx.coord.SaveWorkerJournal(journal))
	if working, err := layeredfs.ReadWorkingChanges(journal.BackingDir); err != nil || len(working.Changes) != 1 {
		t.Fatalf("disconnected view = %+v, %v", working, err)
	}
	path := filepath.Join(fx.baseDir, "recovery", "retention", "claim-cp-cp-held.json")
	raw, err := os.ReadFile(path)
	testutil.FailErr(t, "read claim", err)
	testutil.FailErr(t, "damage claim", os.WriteFile(path, []byte("{"), 0o600))
	if err := releaseWorker(t, fx.coord, "held"); err == nil {
		t.Fatal("closed a release without reading the worker's own claim")
	}
	if journal, err := fx.coord.LoadWorkerJournal("held"); err != nil || journal.LastPublishedCheckpointID != "cp-held" {
		t.Fatalf("pending release lost its journal: %+v, %v", journal, err)
	}
	_, _, reopened, err := reopenRecoveryStores(t, fx, "new-boot")
	testutil.FailErr(t, "reopen", err)
	if report := reopened.RecoverWorkerRuntime(ctx, "independent"); !report.Deletable() {
		t.Fatalf("unrelated claim stopped settlement: %+v", report)
	}
	testutil.FailErr(t, "release independent worker", releaseWorker(t, reopened, "independent"))
	if _, err := reopened.CollectGarbage(ctx); err == nil {
		t.Fatal("collection ignored unreadable claims")
	}
	testutil.FailErr(t, "repair claim", os.WriteFile(path, raw, 0o600))
	testutil.FailErr(t, "complete pending release", releaseWorker(t, reopened, "held"))
	if _, err := reopened.LoadWorkerJournal("held"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("journal still pending: %v", err)
	}
	claims, err := reopened.ListClaims()
	if err != nil || len(claims) != 0 {
		t.Fatalf("orphan claims: %+v, %v", claims, err)
	}
	_, err = reopened.CollectGarbage(ctx)
	testutil.FailErr(t, "collect", err)
	if ids, err := fx.cpStore.CheckpointIDs(); err != nil || len(ids) != 0 {
		t.Fatalf("orphan checkpoints: %v, %v", ids, err)
	}
}
