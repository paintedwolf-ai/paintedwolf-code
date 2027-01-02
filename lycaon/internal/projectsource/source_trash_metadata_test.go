package projectsource

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/textfile"
)

func TestTrashReclamationMetadataRollsBackAndRetries(t *testing.T) {
	for _, path := range []string{"history", "discarded mutation"} {
		for _, projection := range []string{"mutation", "undo", "redo"} {
			t.Run(path+"/"+projection, func(t *testing.T) {
				service, project, root, _ := sourceMutationFixture(t)
				t.Cleanup(func() { testutil.FailErr(t, "close service", service.Close()) })
				testutil.FailErr(t, "seed removed file", os.WriteFile(filepath.Join(root, "entry"), []byte("retained"), 0o600))
				id, err := service.RemoveEntry(t.Context(), agentRemoval(t, project, "entry", textfile.SHA256([]byte("retained"))))
				testutil.FailErr(t, "remove actual source entry", err)
				testutil.FailErr(t, "finish initial reclamation", service.WaitReclamation(t.Context()))
				testutil.FailErr(t, "stop asynchronous reclaimer", service.Close())
				var pass recoveryPass
				entries, err := pass.loadHistory(t.Context(), service.History.db)
				testutil.FailErr(t, "load retained recovery metadata", err)
				if len(entries) != 1 || entries[0].UndoPlan.NativeTrash == nil || entries[0].RedoPlan.NativeTrash == nil {
					t.Fatalf("expected actual removal recovery plans: %+v", entries)
				}
				slot := entries[0].UndoPlan.NativeTrash.Receipt.Path
				if _, err := os.Lstat(slot); err != nil {
					testutil.FailErr(t, "verify retained physical slot", err)
				}
				service.History.SetRecoveryQuotaBytes(1)
				reclaim := func() error { return reclaimMovedAsideRecovery(t.Context(), service) }
				if path == "discarded mutation" {
					// This pass receives the already-computed set of reachable slots.
					reclaim = func() error {
						var pass recoveryPass
						records, err := pass.loadMutations(t.Context(), service.Journal.db)
						if err != nil {
							return err
						}
						err = pass.reclaimDiscardedMutationSlots(t.Context(), service.Journal.db, records, map[string]bool{})
						return errors.Join(pass.err, err)
					}
				}
				table, column, field := "source_mutations", "plan_json", "$.native_trash.reclaimed"
				if projection != "mutation" {
					table, column = "source_history_entries", projection+"_plan_json"
				}
				trigger := fmt.Sprintf(`CREATE TRIGGER fail_trash_metadata BEFORE UPDATE OF %s ON %s
 WHEN NEW.id='%s' AND json_extract(NEW.%s,'%s')=1
 BEGIN SELECT RAISE(ABORT,'injected trash metadata failure'); END`, column, table, id, column, field)
				_, err = service.Journal.db.ExecContext(t.Context(), trigger)
				testutil.FailErr(t, "install metadata failure", err)
				if err := reclaim(); err == nil || !strings.Contains(err.Error(), "injected trash metadata failure") {
					t.Fatalf("reclaim did not report failed %s projection: %v", projection, err)
				}
				assertTrashMetadataReclaimed(t, service, id, 0)
				if _, err := os.Lstat(slot); !os.IsNotExist(err) {
					t.Fatalf("physical removal did not precede metadata failure: %v", err)
				}
				_, err = service.Journal.db.ExecContext(t.Context(), `DROP TRIGGER fail_trash_metadata`)
				testutil.FailErr(t, "remove injected failure", err)
				// Each pass reloads its plans from SQLite, including after rollback.
				testutil.FailErr(t, "retry actual reclamation with missing slot", reclaim())
				assertTrashMetadataReclaimed(t, service, id, 1)
				testutil.FailErr(t, "repeat completed reclamation", reclaim())
				if _, err := os.Lstat(filepath.Join(root, "entry")); !os.IsNotExist(err) {
					t.Fatalf("reclamation resurrected source entry: %v", err)
				}
			})
		}
	}
}

func assertTrashMetadataReclaimed(t *testing.T, service *SourceMutationService, id string, want int) {
	t.Helper()
	var mutation, undo, redo int
	testutil.FailErr(t, "read all durable trash projections", service.Journal.db.QueryRowContext(t.Context(), `
 SELECT COALESCE(json_extract(m.plan_json,'$.native_trash.reclaimed'),0),
 COALESCE(json_extract(h.undo_plan_json,'$.native_trash.reclaimed'),0),
 COALESCE(json_extract(h.redo_plan_json,'$.native_trash.reclaimed'),0)
 FROM source_mutations m JOIN source_history_entries h ON h.id=m.id WHERE m.id=?`, id).Scan(&mutation, &undo, &redo))
	if mutation != want || undo != want || redo != want {
		t.Fatalf("reclaimed mutation/undo/redo=%d/%d/%d, want all %d", mutation, undo, redo, want)
	}
}

func TestTrashReclamationMetadataAfterRedoUpdatesMatchingUndoOnly(t *testing.T) {
	for _, path := range []string{"history", "discarded mutation"} {
		for _, projection := range []string{"mutation", "undo"} {
			t.Run(path+"/"+projection, func(t *testing.T) {
				service, project, root, _ := sourceMutationFixture(t)
				t.Cleanup(func() { testutil.FailErr(t, "close service", service.Close()) })
				testutil.FailErr(t, "seed removed file", os.WriteFile(filepath.Join(root, "entry"), []byte("retained"), 0o600))

				id, err := service.RemoveEntry(t.Context(), agentRemoval(t, project, "entry", textfile.SHA256([]byte("retained"))))
				testutil.FailErr(t, "remove initial entry", err)
				_, err = service.Undo(t.Context(), "undo-1", project, SourceHistoryMutationRequest{ExpectedEntryID: id})
				testutil.FailErr(t, "undo initial removal", err)
				testutil.FailErr(t, "finish undo reclamation", service.WaitReclamation(t.Context()))

				const redoID = "repeat"
				_, err = service.Redo(t.Context(), redoID, project, SourceHistoryMutationRequest{ExpectedEntryID: id})
				testutil.FailErr(t, "redo removal", err)
				testutil.FailErr(t, "finish redo reclamation", service.WaitReclamation(t.Context()))
				testutil.FailErr(t, "stop asynchronous reclaimer", service.Close())

				var pass recoveryPass
				entries, err := pass.loadHistory(t.Context(), service.History.db)
				testutil.FailErr(t, "load history after redo", err)
				if len(entries) != 1 || entries[0].ID != id ||
					entries[0].UndoPlan.NativeTrash == nil || entries[0].UndoPlan.NativeTrash.RecoveryKey != redoID ||
					entries[0].RedoPlan.NativeTrash == nil || entries[0].RedoPlan.NativeTrash.RecoveryKey != id {
					t.Fatalf("expected distinct redo/undo keys (%q/%q), got %+v", id, redoID, entries)
				}
				slot := entries[0].UndoPlan.NativeTrash.Receipt.Path
				if _, err := os.Lstat(slot); err != nil {
					testutil.FailErr(t, "verify live redo physical slot", err)
				}

				service.History.SetRecoveryQuotaBytes(1)
				reclaim := func() error { return reclaimMovedAsideRecovery(t.Context(), service) }
				if path == "discarded mutation" {
					reclaim = func() error {
						var pass recoveryPass
						records, err := pass.loadMutations(t.Context(), service.Journal.db)
						if err != nil {
							return err
						}
						err = pass.reclaimDiscardedMutationSlots(t.Context(), service.Journal.db, records, map[string]bool{})
						return errors.Join(pass.err, err)
					}
				}

				table, column, targetID := "source_mutations", "plan_json", redoID
				if projection == "undo" {
					table, column, targetID = "source_history_entries", "undo_plan_json", id
				}
				trigger := fmt.Sprintf(`CREATE TRIGGER fail_redo_trash_metadata BEFORE UPDATE OF %s ON %s
 WHEN NEW.id='%s' AND json_extract(NEW.%s,'$.native_trash.reclaimed')=1
 BEGIN SELECT RAISE(ABORT,'injected redo trash metadata failure'); END`, column, table, targetID, column)
				_, err = service.Journal.db.ExecContext(t.Context(), trigger)
				testutil.FailErr(t, "install redo metadata failure", err)

				if err := reclaim(); err == nil || !strings.Contains(err.Error(), "injected redo trash metadata failure") {
					t.Fatalf("reclaim did not report failed %s projection: %v", projection, err)
				}
				assertRedoTrashMetadata(t, service, id, redoID, 0, 0, 0, 0)
				if _, err := os.Lstat(slot); !os.IsNotExist(err) {
					t.Fatalf("physical removal did not precede metadata failure: %v", err)
				}

				_, err = service.Journal.db.ExecContext(t.Context(), `DROP TRIGGER fail_redo_trash_metadata`)
				testutil.FailErr(t, "remove injected failure", err)
				testutil.FailErr(t, "retry redo reclamation after rollback", reclaim())
				assertRedoTrashMetadata(t, service, id, redoID, 0, 1, 1, 0)
			})
		}
	}
}

func assertRedoTrashMetadata(t *testing.T, service *SourceMutationService, origID, redoID string, wantOrigMut, wantRedoMut, wantUndo, wantRedo int) {
	t.Helper()
	var origMut, redoMut, undo, redo int
	testutil.FailErr(t, "read original mutation trash", service.Journal.db.QueryRowContext(t.Context(),
		`SELECT COALESCE(json_extract(plan_json,'$.native_trash.reclaimed'),0) FROM source_mutations WHERE id=?`, origID).Scan(&origMut))
	testutil.FailErr(t, "read redo mutation trash", service.Journal.db.QueryRowContext(t.Context(),
		`SELECT COALESCE(json_extract(plan_json,'$.native_trash.reclaimed'),0) FROM source_mutations WHERE id=?`, redoID).Scan(&redoMut))
	testutil.FailErr(t, "read history trash projections", service.Journal.db.QueryRowContext(t.Context(),
		`SELECT COALESCE(json_extract(undo_plan_json,'$.native_trash.reclaimed'),0), COALESCE(json_extract(redo_plan_json,'$.native_trash.reclaimed'),0) FROM source_history_entries WHERE id=?`, origID).Scan(&undo, &redo))
	if origMut != wantOrigMut || redoMut != wantRedoMut || undo != wantUndo || redo != wantRedo {
		t.Fatalf("reclaimed origMut/redoMut/undo/redo=%d/%d/%d/%d, want %d/%d/%d/%d",
			origMut, redoMut, undo, redo, wantOrigMut, wantRedoMut, wantUndo, wantRedo)
	}
}
