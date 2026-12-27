package projectsource

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/testutil"
)

func retryFailedRestore(t *testing.T, s *SourceMutationService, p *Project) string {
	t.Helper()
	id, _ := moveQuotaFile(t, s, p, "item")
	failure := errors.New("relocation refused")
	s.Effects.relocate = func(from, to fseffect.Location, expected string) error { return failure }
	_, err := s.Undo(t.Context(), "failed", p, SourceHistoryMutationRequest{ExpectedEntryID: id})
	if !errors.Is(err, failure) {
		t.Fatalf("first restore error = %v", err)
	}
	s.Effects.relocate = fseffect.RelocateGuarded
	if row := recoveryMoveRecord(t, s, "failed"); row.Status != SourceMutationFailed || !row.Plan.EffectStarted {
		t.Fatal("first restore did not reach relocation")
	}
	undoHistoryHead(t, s, p, id)
	if !recoveryMoveRecord(t, s, id).Plan.NativeTrash.PutBack {
		t.Fatal("second restore did not settle the move")
	}
	return id
}

// Memory has no maintenance scheduler. Remove the same settled records
// one at a time and check cleanup after each boundary in both stores.
func expireRestoreRecord(t *testing.T, s *SourceMutationService, key string) {
	t.Helper()
	if s.Journal.db == nil {
		delete(s.Journal.memory, key)
	} else {
		cfg := db.DefaultRetention()
		cfg.Enabled, cfg.BatchSize = true, 1
		_, err := db.RunMaintenancePass(t.Context(), s.History.db, cfg, true)
		testutil.FailErr(t, "expire one operation", err)
	}
	_, found, err := s.Journal.load(t.Context(), key)
	testutil.FailErr(t, "check expired operation", err)
	if found {
		t.Fatalf("operation %s survived its retention batch", key)
	}
}

func TestFailedRestoreAfterMoveExpiry(t *testing.T) {
	for _, memory := range []bool{false, true} {
		for _, order := range []string{"younger", "redo", "move first", "failure first"} {
			t.Run(fmt.Sprintf("memory=%t/%s", memory, order), func(t *testing.T) {
				s, p, reclaim := movedQuotaFixture(t, memory)
				id := retryFailedRestore(t, s, p)
				if order == "redo" {
					redoHistoryHead(t, s, p, id)
				}
				first, second := id, "failed"
				if order == "failure first" {
					first, second = second, first
				}
				if !memory {
					old := time.Now().UTC().Add(-2 * db.DefaultOperationJournalRetention)
					_, err := s.Journal.db.ExecContext(t.Context(), "UPDATE source_mutations SET created_at=? WHERE id=? OR (id='failed' AND ?)", old.Format(time.RFC3339Nano), id, order != "younger")
					testutil.FailErr(t, "age journal", err)
					if order == "failure first" {
						_, err = s.Journal.db.ExecContext(t.Context(), "UPDATE source_mutations SET rowid=-1 WHERE id='failed'")
						testutil.FailErr(t, "reverse batch order", err)
					}
				}
				expireRestoreRecord(t, s, first)
				recoveryMoveRecord(t, s, second)
				cleanup := func(key string) {
					t.Helper()
					slot := seedRecoverySlot(t, s, p, key, SourceMutationCommitted, true)
					testutil.FailErr(t, "clean up independent deletion", reclaim())
					if _, err := os.Lstat(slot); !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("expired restore blocked cleanup of %s: %v", key, err)
					}
				}
				cleanup("unrelated")
				switch order {
				case "move first", "failure first":
					expireRestoreRecord(t, s, second)
					cleanup("another")
				case "redo":
					undoHistoryHead(t, s, p, id)
				}
				assertSourceHistoryFile(t, p.Roots[0].Path, "item", "item")
			})
		}
	}
}

func TestFailedRestoreNeedsValidEvidence(t *testing.T) {
	for _, memory := range []bool{false, true} {
		for _, damage := range []string{"key", "receipt", "mismatch", "undecodable", "other kind"} {
			t.Run(fmt.Sprintf("memory=%t/%s", memory, damage), func(t *testing.T) {
				s, p, reclaim := movedQuotaFixture(t, memory)
				id := retryFailedRestore(t, s, p)
				row := recoveryMoveRecord(t, s, id)
				switch damage {
				case "key", "receipt":
					row = recoveryMoveRecord(t, s, "failed")
					if damage == "key" {
						row.Plan.NativeTrash.RecoveryKey = "absent"
					} else {
						row.Plan.NativeTrash.Receipt.Path = ""
					}
					testutil.FailErr(t, "damage failed restore", s.Journal.update(t.Context(), row))
					if !memory {
						_, err := s.Journal.db.ExecContext(t.Context(), "UPDATE source_mutations SET created_at=? WHERE id=?", time.Now().UTC().Add(-2*db.DefaultOperationJournalRetention).Format(time.RFC3339Nano), id)
						testutil.FailErr(t, "age settled move", err)
					}
					expireRestoreRecord(t, s, id)
				case "mismatch":
					row.Plan.Path = "other"
					testutil.FailErr(t, "change move path", s.Journal.update(t.Context(), row))
				case "undecodable":
					if memory {
						row.Plan = sourceMutationPlan{}
						testutil.FailErr(t, "clear move plan", s.Journal.update(t.Context(), row))
					} else {
						_, err := s.Journal.db.ExecContext(t.Context(), "UPDATE source_mutations SET plan_json='' WHERE id=?", id)
						testutil.FailErr(t, "damage move encoding", err)
					}
				case "other kind":
					if memory {
						s.Journal.memory[id].Kind = "write"
					} else {
						_, err := s.Journal.db.ExecContext(t.Context(), "UPDATE source_mutations SET kind='write' WHERE id=?", id)
						testutil.FailErr(t, "replace move with another operation", err)
					}
				}
				slot := seedRecoverySlot(t, s, p, "held", SourceMutationCommitted, true)
				if err := reclaim(); err == nil {
					t.Error("cleanup accepted damaged evidence")
				}
				assertSourceHistoryFile(t, filepath.Dir(slot), filepath.Base(slot), "held")
			})
		}
	}
}
