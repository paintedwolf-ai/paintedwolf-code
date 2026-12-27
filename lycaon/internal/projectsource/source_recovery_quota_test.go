package projectsource

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
)

func independentRecoveryProject(t *testing.T, s *SourceMutationService) *Project {
	t.Helper()
	root := t.TempDir()
	projectID := "00000000-0000-4000-8000-000000000002"
	rootID := "other"
	if s.Journal.db != nil {
		rootID = testdbseed.InsertProjectRoot(t, s.Journal.db, projectID, root)
	}
	return &Project{ID: projectID, Roots: []Root{{ID: rootID, ProjectID: projectID, Path: root, IsPrimary: true}}}
}

func recoveryMoveRecord(t *testing.T, s *SourceMutationService, id string) *sourceMutationRow {
	t.Helper()
	row, ok, err := s.Journal.load(t.Context(), id)
	testutil.FailErr(t, "read moving record", err)
	if !ok || row.Plan.NativeTrash == nil {
		t.Fatalf("missing move %q", id)
	}
	return row
}

func TestRecoveryRequiresLiveMoveProof(t *testing.T) {
	for _, memory := range []bool{false, true} {
		for _, damage := range []string{"path", "missing", "key", "identity", "foreign", "journal", "previous"} {
			t.Run(fmt.Sprintf("memory=%t/%s", memory, damage), func(t *testing.T) {
				s, p, reclaim := movedQuotaFixture(t, memory)
				held := seedRecoverySlot(t, s, p, "held", SourceMutationCommitted, true)
				independent := seedRecoverySlot(t, s, independentRecoveryProject(t, s), "good", SourceMutationCommitted, true)
				id, slot := moveQuotaFile(t, s, p, "item")
				if damage == "previous" || damage == "key" || damage == "missing" {
					undoHistoryHead(t, s, p, id)
					_, err := s.Redo(t.Context(), "repeat", p, SourceHistoryMutationRequest{ExpectedEntryID: id})
					testutil.FailErr(t, "repeat deletion", err)
					slot = filepath.Join(settingsoverlay.RecoveryDir(p.Roots[0].Path), recoverySlotName("repeat"))
				}
				entry, err := s.History.historyEntry(t.Context(), p.ID, "applied", "DESC")
				testutil.FailErr(t, "load live undo", err)
				if entry == nil || entry.ID != id || entry.UndoPlan.NativeTrash == nil {
					t.Fatal("missing live undo")
				}
				trash := *entry.UndoPlan.NativeTrash
				entry.UndoPlan.NativeTrash = &trash
				switch damage {
				case "path":
					trash.Receipt.Path = ""
				case "missing":
					entry.UndoPlan.NativeTrash = nil
				case "key":
					trash.RecoveryKey = id
				case "identity":
					trash.Receipt.Identity = "unrelated"
				case "foreign":
					trash = *recoveryMoveRecord(t, s, "held").Plan.NativeTrash
				case "previous":
					trash = *recoveryMoveRecord(t, s, id).Plan.NativeTrash
				case "journal":
					row := recoveryMoveRecord(t, s, id)
					row.Plan.NativeTrash.RecoveryKey = "another"
					testutil.FailErr(t, "damage journal key", s.Journal.update(t.Context(), row))
				}
				if memory {
					s.History.history[id].UndoPlan = entry.UndoPlan
				} else {
					raw, err := json.Marshal(entry.UndoPlan)
					testutil.FailErr(t, "encode damaged undo", err)
					_, err = s.Journal.db.ExecContext(t.Context(), "UPDATE source_history_entries SET undo_plan_json=? WHERE id=?", string(raw), id)
					testutil.FailErr(t, "store damaged undo", err)
				}
				if err := reclaim(); err == nil {
					t.Error("reclamation accepted conflicting evidence")
				}
				assertSourceHistoryFile(t, filepath.Dir(slot), filepath.Base(slot), "item")
				assertSourceHistoryFile(t, filepath.Dir(held), filepath.Base(held), "held")
				if _, err := os.Lstat(independent); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("independent retirement blocked: %v", err)
				}
			})
		}
	}
}

func TestRecoveryFollowsRedoMove(t *testing.T) {
	for _, memory := range []bool{false, true} {
		for _, between := range []bool{false, true} {
			t.Run(fmt.Sprintf("memory=%t/reclaimBetween=%t", memory, between), func(t *testing.T) {
				s, p, reclaim := movedQuotaFixture(t, memory)
				id, _ := moveQuotaFile(t, s, p, "item")
				undoHistoryHead(t, s, p, id)
				if between {
					testutil.FailErr(t, "retire consumed copy", reclaim())
				}
				_, err := s.Redo(t.Context(), "repeat", p, SourceHistoryMutationRequest{ExpectedEntryID: id})
				testutil.FailErr(t, "repeat deletion", err)
				entry, err := s.History.historyEntry(t.Context(), p.ID, "applied", "DESC")
				testutil.FailErr(t, "read both directions", err)
				if entry == nil || entry.UndoPlan.NativeTrash.RecoveryKey != "repeat" || entry.RedoPlan.NativeTrash.RecoveryKey != id {
					t.Fatalf("directions lost separate move records: %+v", entry)
				}
				testutil.FailErr(t, "protect current undo", reclaim())
				undoHistoryHead(t, s, p, id)
				testutil.FailErr(t, "retire latest consumed copy", reclaim())
				assertSourceHistoryFile(t, p.Roots[0].Path, "item", "item")
				for _, key := range []string{id, "repeat"} {
					row := recoveryMoveRecord(t, s, key)
					if !row.Plan.NativeTrash.Reclaimed {
						t.Fatalf("consumed copy still outstanding: %+v", row)
					}
					if _, err := os.Lstat(row.Plan.NativeTrash.Receipt.Path); !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("consumed copy still present: %v", err)
					}
				}
			})
		}
	}
}

// Version 1.0.2 kept the discarded contents in a manifest. Only the Redo
// plan carried disposal, and neither direction had a native receipt.
func TestRecoveryFrom102Discard(t *testing.T) {
	for _, damage := range []string{"none", "missing count", "partial receipt"} {
		t.Run(damage, func(t *testing.T) {
			s, p, reclaim := movedQuotaFixture(t, false)
			root := p.Roots[0].Path
			file := filepath.Join(root, "saved")
			testutil.FailErr(t, "write saved content", os.WriteFile(file, []byte("original"), 0o600))
			const id = "retained"
			removal := agentRemoval(t, p, "saved", "")
			plan, err := s.prepareAgentRemoval(t.Context(), id, removal)
			testutil.FailErr(t, "prepare source", err)
			plan.sourceMutationPublication = sourceMutationPublication{}
			plan.sourceMutationRecovery = sourceMutationRecovery{RecoveryID: id, Disposal: sourceDisposalDiscard}
			row := &sourceMutationRow{ID: id, ProjectID: p.ID, Kind: "delete", Plan: *plan, Status: SourceMutationPrepared, memory: removal.Memory}
			testutil.FailErr(t, "record deletion", s.Journal.insert(t.Context(), row))
			testutil.FailErr(t, "save manifest", s.recovery.captureRecovery(t.Context(), &row.Plan, file, row.memory))
			_, err = s.resume(t.Context(), row)
			testutil.FailErr(t, "discard saved entry", err)
			_, err = s.Journal.db.ExecContext(t.Context(), "UPDATE source_history_entries SET undo_plan_json=json_remove(undo_plan_json,'$.disposal') WHERE id=?", id)
			testutil.FailErr(t, "store released undo plan", err)
			switch damage {
			case "missing count":
				_, err = s.Journal.db.ExecContext(t.Context(), "UPDATE source_history_entries SET undo_plan_json=json_remove(undo_plan_json,'$.recovery_count') WHERE id=?", id)
			case "partial receipt":
				_, err = s.Journal.db.ExecContext(t.Context(), "UPDATE source_history_entries SET undo_plan_json=json_set(undo_plan_json,'$.native_trash',json('{}')) WHERE id=?", id)
			}
			testutil.FailErr(t, "prepare history case", err)
			slot := seedRecoverySlot(t, s, p, "retired", SourceMutationCommitted, true)
			err = reclaim()
			if damage != "none" {
				if err == nil {
					t.Error("accepted incomplete history")
				}
				assertSourceHistoryFile(t, filepath.Dir(slot), filepath.Base(slot), "retired")
				return
			}
			testutil.FailErr(t, "reclaim alongside released discard", err)
			if _, err := os.Lstat(slot); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("saved manifest blocked independent retirement: %v", err)
			}
			undoHistoryHead(t, s, p, id)
			assertSourceHistoryFile(t, root, "saved", "original")
		})
	}
}

func TestRecoveryRechecksUnconfirmedQuotaDecision(t *testing.T) {
	for _, memory := range []bool{false, true} {
		t.Run(fmt.Sprint(memory), func(t *testing.T) {
			s, p, reclaim := movedQuotaFixture(t, memory)
			id, _ := moveQuotaFile(t, s, p, "saved")
			// Interrupt after marking history but before marking the journal.
			if memory {
				s.History.history[id].UndoPlan.NativeTrash.Reclaiming = true
			} else {
				_, err := s.Journal.db.ExecContext(t.Context(), "UPDATE source_history_entries SET undo_plan_json=json_set(undo_plan_json,'$.native_trash.reclaiming',json('true')) WHERE id=?", id)
				testutil.FailErr(t, "mark history only", err)
			}
			testutil.FailErr(t, "reconsider current quota", reclaim())
			undoHistoryHead(t, s, p, id)
			assertSourceHistoryFile(t, p.Roots[0].Path, "saved", "saved")
		})
	}
}

func TestRestoredMoveSurvivesHistoryAndJournalRetention(t *testing.T) {
	for _, memory := range []bool{false, true} {
		for _, scenario := range []string{"current", "earlier", "missing disposal", "missing key", "missing identity"} {
			t.Run(fmt.Sprintf("memory=%t/%s", memory, scenario), func(t *testing.T) {
				s, p, reclaim := movedQuotaFixture(t, memory)
				id, slot := moveQuotaFile(t, s, p, "item")
				const undo = "restore-item"
				_, err := s.Undo(t.Context(), undo, p, SourceHistoryMutationRequest{ExpectedEntryID: id})
				testutil.FailErr(t, "restore item", err)
				move := recoveryMoveRecord(t, s, id)
				if scenario == "current" {
					if !move.Plan.NativeTrash.Reclaimed {
						t.Error("restore committed without retiring the move")
					}
				} else {
					// Earlier restores committed without consuming the move.
					move.Plan.NativeTrash.Reclaimed = false
					testutil.FailErr(t, "seed earlier move", s.Journal.update(t.Context(), move))
					restore := recoveryMoveRecord(t, s, undo)
					switch scenario {
					case "missing disposal":
						restore.Plan.Disposal = ""
					case "missing key":
						restore.Plan.NativeTrash.RecoveryKey = ""
					case "missing identity":
						restore.Plan.NativeTrash.Receipt.Identity = ""
					}
					testutil.FailErr(t, "store earlier restore", s.Journal.update(t.Context(), restore))
				}
				file := filepath.Join(p.Roots[0].Path, "item")
				testutil.FailErr(t, "reuse consumed slot", os.Link(file, slot))
				testutil.FailErr(t, "leave only the new link", os.Remove(file))
				_, err = s.Create(t.Context(), "drop-redo", p, SourceEntryCreateRequest{
					RootID: p.Roots[0].ID, Path: "another", Kind: SourceEntryFile,
				})
				testutil.FailErr(t, "replace undone history with a new action", err)
				redo, err := s.History.historyEntry(t.Context(), p.ID, "undone", "ASC")
				testutil.FailErr(t, "read redo history", err)
				if redo != nil {
					t.Fatal("old redo still available")
				}
				expired := seedRecoverySlot(t, s, p, "expired", SourceMutationCommitted, true)
				if !memory {
					old := time.Now().UTC().Add(-2 * db.DefaultOperationJournalRetention)
					_, err = s.Journal.db.ExecContext(t.Context(), "UPDATE source_mutations SET created_at=? WHERE id IN (?,?)", old.Format(time.RFC3339Nano), id, undo)
					testutil.FailErr(t, "age both journal rows", err)
					runJournalRetention(t, s)
					_, found, err := s.Journal.load(t.Context(), undo)
					testutil.FailErr(t, "read restore after maintenance", err)
					if found != (scenario != "current") {
						t.Errorf("restore retained=%t while move still eligible=%t", found, scenario != "current")
					}
				}
				err = reclaim()
				if scenario == "missing key" || scenario == "missing identity" {
					if err == nil {
						t.Error("damaged restore not reported")
					}
					assertSourceHistoryFile(t, filepath.Dir(slot), filepath.Base(slot), "item")
					assertSourceHistoryFile(t, filepath.Dir(expired), filepath.Base(expired), "expired")
					return
				}
				testutil.FailErr(t, "reclaim after history loss", err)
				assertSourceHistoryFile(t, filepath.Dir(slot), filepath.Base(slot), "item")
				if _, err := os.Stat(expired); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("unconsumed expired copy was not retired: %v", err)
				}
				if !memory {
					runJournalRetention(t, s)
					for _, key := range []string{id, undo} {
						if _, found, err := s.Journal.load(t.Context(), key); err != nil || found {
							t.Fatalf("consumed journal record %q remains: %v", key, err)
						}
					}
				}
				testutil.FailErr(t, "reclaim after consumption records expire", reclaim())
				assertSourceHistoryFile(t, filepath.Dir(slot), filepath.Base(slot), "item")
			})
		}
	}
}

func runJournalRetention(t *testing.T, s *SourceMutationService) {
	t.Helper()
	cfg := db.DefaultRetention()
	cfg.Enabled = true
	_, err := db.RunMaintenancePass(t.Context(), s.History.db, cfg, true)
	testutil.FailErr(t, "run journal retention", err)
}
