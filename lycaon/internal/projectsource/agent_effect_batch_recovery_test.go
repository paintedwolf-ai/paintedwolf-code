package projectsource

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/sourceeffect"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestAgentEffectBatchRecordsWrittenEditDespiteLaterError(t *testing.T) {
	service, p, root, _ := sourceMutationFixture(t)
	plan := batchFilePlan(p, root, "written.txt", "published-bytes")
	batch, err := service.PrepareEffects(t.Context(), testSourceOperationMemory(t), []sourceeffect.Plan{plan})
	testutil.FailErr(t, "prepare batch", err)
	id := batch.IDs()[0]

	// Write the file, then simulate a later error after publication crossed rename
	// (and even after a subsequent external edit changed the bytes on disk).
	result, err := fseffect.Replace(fseffect.ReplaceRequest{
		Location: plan.Target,
		Source:   strings.NewReader("published-bytes"),
		Mode:     0o644,
	})
	testutil.FailErr(t, "publish file", err)
	testutil.FailErr(t, "later edit", os.WriteFile(filepath.Join(root, "written.txt"), []byte("newer"), 0o644))

	laterErr := errors.New("post-write sync error")
	testutil.FailErr(t, "record completion with later error", batch.Record(t.Context(), []sourceeffect.Completion{{
		Attempted: true,
		Result:    result,
		Err:       laterErr,
	}}))
	testutil.FailErr(t, "settle batch", service.SettleEffects(t.Context(), []sourceeffect.PendingEffects{batch}))

	row, found, err := service.Journal.load(t.Context(), id)
	testutil.FailErr(t, "load journal", err)
	if !found || row.Status != SourceMutationCommitted {
		t.Fatalf("status = %s, want %s", row.Status, SourceMutationCommitted)
	}
	var count int
	testutil.FailErr(t, "count operations", service.Journal.db.QueryRowContext(t.Context(),
		`SELECT count(*) FROM source_operations WHERE operation_key=?`, id).Scan(&count))
	if count != 1 {
		t.Fatalf("attributed operations = %d, want 1", count)
	}
}

func TestAgentEffectBatchCrashNeverCreditsUnwrittenMatchingFile(t *testing.T) {
	service, p, root, _ := sourceMutationFixture(t)
	// File already exists on disk with matching bytes before the batch ever writes.
	testutil.FailErr(t, "seed preexisting matching file", os.WriteFile(filepath.Join(root, "preexisting.txt"), []byte("same"), 0o644))
	plan := batchFilePlan(p, root, "preexisting.txt", "same")
	batch, err := service.PrepareEffects(t.Context(), testSourceOperationMemory(t), []sourceeffect.Plan{plan})
	testutil.FailErr(t, "prepare batch", err)
	id := batch.IDs()[0]
	id := batch.IDs()[0]
	// Simulate crash before Record() runs (release in-memory locks without recording).
	batch.Close()

	restarted := NewSourceMutationService(service.Journal.db, service.settlement.recorder.(*sourceledger.Store))
	testutil.FailErr(t, "recover after crash", restarted.Recover(t.Context()))

	row, found, err := restarted.Journal.load(t.Context(), id)
	testutil.FailErr(t, "load recovered row", err)
	if !found || row.Status != SourceMutationDiverged {
		t.Fatalf("unproven batch row status = %s, want %s", row.Status, SourceMutationDiverged)
	}
	var count int
	testutil.FailErr(t, "count operations", service.Journal.db.QueryRowContext(t.Context(),
		`SELECT count(*) FROM source_operations WHERE operation_key=?`, id).Scan(&count))
	if count != 0 {
		t.Fatalf("unproven batch entry credited %d operations, want 0", count)
	}
}

func TestAgentEffectBatchRecordRefusesUncommittedMatchingWriteAndMissingDelete(t *testing.T) {
	service, p, root, _ := sourceMutationFixture(t)

	// 1. Refused write where destination already has matching bytes.
	testutil.FailErr(t, "seed matching file", os.WriteFile(filepath.Join(root, "refused.txt"), []byte("already-here"), 0o644))
	writePlan := batchFilePlan(p, root, "refused.txt", "already-here")

	// 2. Delete of a missing file (destination absent on disk).
	deletePlan := batchFilePlan(p, root, "missing.txt", "")
	deletePlan.Record.Op = api.SourceChangeOpDelete
	deletePlan.Change.Op = api.SourceChangeOpDelete

	batch, err := service.PrepareEffects(t.Context(), testSourceOperationMemory(t), []sourceeffect.Plan{writePlan, deletePlan})
	testutil.FailErr(t, "prepare batch", err)
	ids := batch.IDs()

	testutil.FailErr(t, "record uncommitted outcomes", batch.Record(t.Context(), []sourceeffect.Completion{
		{
			Attempted: true,
			Result:    fseffect.Result{Publication: fseffect.PublicationNotCommitted},
			Err:       errors.New("write refused before rename"),
		},
		{
			Attempted: true,
			Result:    fseffect.Result{Publication: fseffect.PublicationNotCommitted},
			Err:       os.ErrNotExist,
		},
	}))
	testutil.FailErr(t, "settle batch", service.SettleEffects(t.Context(), []sourceeffect.PendingEffects{batch}))

	for _, id := range ids {
		row, found, err := service.Journal.load(t.Context(), id)
		testutil.FailErr(t, "load journal "+id, err)
		if !found || row.Status != SourceMutationFailed {
			t.Fatalf("row %s status = %s, want %s", id, row.Status, SourceMutationFailed)
		}
		var count int
		testutil.FailErr(t, "count operations "+id, service.Journal.db.QueryRowContext(t.Context(),
			`SELECT count(*) FROM source_operations WHERE operation_key=?`, id).Scan(&count))
		if count != 0 {
			t.Fatalf("uncommitted entry %s credited %d operations, want 0", id, count)
		}
	}
}
