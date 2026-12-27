package projectsource

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/desktoptrash"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
)

func seedRecoverySlot(t *testing.T, s *SourceMutationService, p *Project, id string, status SourceMutationStatus, receipt bool) string {
	t.Helper()
	root := p.Roots[0].Path
	original := filepath.Join(root, id)
	testutil.FailErr(t, "seed original", os.WriteFile(original, []byte(id), 0600))
	plan, err := s.prepareAgentRemoval(t.Context(), id, agentRemoval(t, p, id, ""))
	testutil.FailErr(t, "prepare retained deletion", err)
	if plan.NativeTrash == nil {
		t.Fatal("missing recovery plan")
	}
	testutil.FailErr(t, "prepare recovery area", prepareRecoveryArea(root))
	slot := filepath.Join(settingsoverlay.RecoveryDir(root), recoverySlotName(id))
	plan.DeleteIdentity, err = fspath.EntryIdentity(original)
	testutil.FailErr(t, "identify selected file", err)
	plan.EffectStarted, plan.DeleteStarted = true, true
	testutil.FailErr(t, "publish held entry", os.Rename(original, slot))
	if receipt {
		plan.NativeTrash.Receipt = desktoptrash.NewReceipt(slot, plan.DeleteIdentity)
	}
	at := time.Now().UTC().Add(-2 * db.DefaultOperationJournalRetention)
	testutil.FailErr(t, "store recovery record", s.Journal.insert(t.Context(), &sourceMutationRow{ID: id, ProjectID: p.ID, Kind: "delete", Status: status, Plan: *plan, CreatedAt: at, UpdatedAt: at}))
	return slot
}

func TestRecoverySlotsNeedCommittedProof(t *testing.T) {
	for _, memory := range []bool{false, true} {
		t.Run(fmt.Sprintf("memory=%t", memory), func(t *testing.T) {
			s, p, _, _ := sourceMutationFixture(t)
			if memory {
				s = NewSourceMutationService(nil, nil)
			}
			kept := map[string]string{}
			for _, status := range []SourceMutationStatus{SourceMutationPrepared, SourceMutationFileApplied, SourceMutationFailed, SourceMutationDiverged, SourceMutationCommitted} {
				for _, receipt := range []bool{false, true} {
					if status == SourceMutationCommitted && receipt {
						continue
					}
					id := fmt.Sprintf("%s-%t", status, receipt)
					project := p
					if status == SourceMutationCommitted {
						project = independentRecoveryProject(t, s)
						kept["same-project"] = seedRecoverySlot(t, s, project, "same-project", SourceMutationCommitted, true)
					}
					kept[id] = seedRecoverySlot(t, s, project, id, status, receipt)
				}
			}
			slot := seedRecoverySlot(t, s, p, "different", SourceMutationCommitted, true)
			testutil.FailErr(t, "set aside original", os.Rename(slot, slot+".saved"))
			testutil.FailErr(t, "replace slot", os.WriteFile(slot, []byte("different"), 0600))
			kept["different"] = slot
			cleared := seedRecoverySlot(t, s, p, "retired", SourceMutationCommitted, true)
			for range 2 {
				var err error
				if memory {
					err = reclaimMemoryRecovery(t.Context(), s)
				} else {
					err = reclaimMovedAsideRecovery(t.Context(), s)
				}
				if err == nil {
					t.Error("missing committed receipt was not reported")
				}
			}
			if _, err := os.Lstat(cleared); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("retired slot survived: %v", err)
			}
			for id, path := range kept {
				got, err := os.ReadFile(path)
				if err != nil || string(got) != id {
					t.Errorf("lost %s: %q, %v", id, got, err)
				}
				row, found, err := s.Journal.load(t.Context(), id)
				if err != nil || !found || row.Plan.NativeTrash.Reclaimed {
					t.Errorf("lost or cleared record for %s: %v", id, err)
				}
			}
			if memory {
				return
			}
			cfg := db.DefaultRetention()
			cfg.Enabled = true
			_, err := db.RunMaintenancePass(t.Context(), s.History.db, cfg, true)
			testutil.FailErr(t, "run journal retention", err)
			for id := range kept {
				if _, found, err := s.Journal.load(t.Context(), id); err != nil || !found {
					t.Errorf("retention lost %s: %v", id, err)
				}
			}
			if _, found, err := s.Journal.load(t.Context(), "retired"); err != nil || found {
				t.Errorf("cleared record still present: %v", err)
			}
		})
	}
}

func TestRecoverySlotsRemainIndependentAcrossStores(t *testing.T) {
	a, p, root, _ := sourceMutationFixture(t)
	b, q, _, _ := sourceMutationFixture(t)
	q.Roots[0].Path = root
	first := seedRecoverySlot(t, a, p, "first", SourceMutationCommitted, true)
	second := seedRecoverySlot(t, b, q, "second", SourceMutationCommitted, true)
	testutil.FailErr(t, "clear first store", reclaimMovedAsideRecovery(t.Context(), a))
	if _, err := os.Stat(first); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("first not cleared: %v", err)
	}
	if _, err := os.Stat(second); err != nil {
		t.Fatalf("first store removed second's entry: %v", err)
	}
	later := seedRecoverySlot(t, a, p, "later", SourceMutationCommitted, true)
	testutil.FailErr(t, "clear second store", reclaimMovedAsideRecovery(t.Context(), b))
	if _, err := os.Stat(second); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("second not cleared: %v", err)
	}
	if _, err := os.Stat(later); err != nil {
		t.Fatalf("second store removed first's entry: %v", err)
	}
}

func TestRecoverySlotsReportBrokenPlanAndClearProvenEntry(t *testing.T) {
	for _, column := range []string{"plan_json", "undo_plan_json", "redo_plan_json"} {
		t.Run(column, func(t *testing.T) {
			s, p, reclaim := movedQuotaFixture(t, false)
			other := independentRecoveryProject(t, s)
			held := seedRecoverySlot(t, s, p, "held", SourceMutationCommitted, true)
			good := seedRecoverySlot(t, s, other, "good", SourceMutationCommitted, true)
			damagedID, damaged := moveQuotaFile(t, s, p, "damaged")
			s.History.SetRecoveryQuotaBytes(1)

			table := "source_history_entries"
			if column == "plan_json" {
				table = "source_mutations"
			}
			// A damaged history record can even describe the other project's
			// receipt. Clearing that project must not rewrite this record.
			identity, err := fspath.EntryIdentity(good)
			testutil.FailErr(t, "identify independent copy", err)
			_, err = s.History.db.ExecContext(t.Context(), "UPDATE "+table+" SET "+column+"=json_set("+column+",'$.native_trash.receipt.path',?,'$.native_trash.receipt.identity',?,'$.native_trash.size_measured',123) WHERE id=?", good, identity, damagedID)
			testutil.FailErr(t, "damage one plan", err)
			var before, after string
			read := "SELECT " + column + " FROM " + table + " WHERE id=?"
			testutil.FailErr(t, "read damaged plan", s.History.db.QueryRowContext(t.Context(), read, damagedID).Scan(&before))
			if err := reclaim(); err == nil {
				t.Fatal("missing damaged plan error")
			}
			testutil.FailErr(t, "read plan after reclamation", s.History.db.QueryRowContext(t.Context(), read, damagedID).Scan(&after))
			if before != after {
				t.Error("reclamation rewrote a damaged plan")
			}
			assertSourceHistoryFile(t, filepath.Dir(held), filepath.Base(held), "held")
			assertSourceHistoryFile(t, filepath.Dir(damaged), filepath.Base(damaged), "damaged")
			if _, err := os.Stat(good); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("independent slot not cleared: %v", err)
			}
			row, ok, err := s.Journal.load(t.Context(), "good")
			testutil.FailErr(t, "read retirement", err)
			if !ok || !row.Plan.NativeTrash.Reclaimed {
				t.Fatal("independent retirement missing")
			}
		})
	}
}

func TestRecoverySlotsReconstructInterruptedMoveForUndo(t *testing.T) {
	s, p, root, _ := sourceMutationFixture(t)
	seedRecoverySlot(t, s, p, "interrupted", SourceMutationPrepared, false)
	testutil.FailErr(t, "recover after rename", s.Recover(t.Context()))
	undoHistoryHead(t, s, p, "interrupted")
	assertSourceHistoryFile(t, root, "interrupted", "interrupted")
}

func TestRecoveryFromEarlierDatabaseLeavesLaterMovesInPlace(t *testing.T) {
	s, p, _, _ := sourceMutationFixture(t)
	old := seedRecoverySlot(t, s, p, "old", SourceMutationCommitted, true)
	backup := filepath.Join(t.TempDir(), "backup.db")
	_, err := s.History.db.ExecContext(t.Context(), "VACUUM INTO ?", backup)
	testutil.FailErr(t, "save earlier database", err)
	later := seedRecoverySlot(t, s, p, "later", SourceMutationCommitted, true)
	restored := testdbfixture.OpenPath(t, backup)
	service := NewSourceMutationService(restored, nil)
	t.Cleanup(func() { testutil.FailErr(t, "close restored service", service.Close()) })
	testutil.FailErr(t, "clear earlier slots", reclaimMovedAsideRecovery(t.Context(), service))
	if _, err := os.Stat(old); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("earlier slot not cleared: %v", err)
	}
	data, err := os.ReadFile(later)
	if err != nil || string(data) != "later" {
		t.Errorf("later move lost: %q %v", data, err)
	}
}

func TestRecoveryVerifiesRecordedMove(t *testing.T) {
	for _, status := range []SourceMutationStatus{SourceMutationPrepared, SourceMutationFileApplied} {
		for _, change := range []string{"path", "identity", "replacement", "returned"} {
			t.Run(string(status)+"/"+change, func(t *testing.T) {
				s, p, root, _ := sourceMutationFixture(t)
				const id = "recorded"
				slot := seedRecoverySlot(t, s, p, id, status, true)
				row, ok, err := s.Journal.load(t.Context(), id)
				testutil.FailErr(t, "read pending move", err)
				if !ok {
					t.Fatal("missing pending move")
				}
				switch change {
				case "path":
					row.Plan.NativeTrash.Receipt.Path = slot + ".other"
				case "identity":
					row.Plan.NativeTrash.Receipt.Identity = "wrong"
				case "replacement":
					testutil.FailErr(t, "hold original", os.Rename(slot, slot+".held"))
					testutil.FailErr(t, "replace move", os.WriteFile(slot, []byte("another"), 0o600))
				case "returned":
					testutil.FailErr(t, "return original", os.Rename(slot, filepath.Join(root, id)))
				}
				want := row.Plan.NativeTrash.Receipt
				testutil.FailErr(t, "record pending move", s.Journal.update(t.Context(), row))
				if err := s.Recover(t.Context()); err != nil && !errors.Is(err, ErrSourceMutationDiverged) {
					t.Fatalf("unexpected recovery failure: %v", err)
				}
				row, ok, err = s.Journal.load(t.Context(), id)
				testutil.FailErr(t, "load recovery outcome", err)
				if !ok || row.Status != SourceMutationDiverged || row.Plan.NativeTrash == nil || row.Plan.NativeTrash.Receipt != want {
					t.Fatalf("incorrect move settlement: %+v", row)
				}
				state, err := s.History.State(t.Context(), p.ID)
				testutil.FailErr(t, "read history", err)
				if state.Undo != nil {
					t.Fatalf("invented undo: %+v", state.Undo)
				}
				if change == "returned" {
					assertSourceHistoryFile(t, root, id, id)
				}
			})
		}
	}
}
