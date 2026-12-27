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
	"github.com/lycaon/lycaon/internal/fseffect"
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
					if row.Plan.NativeTrash.Reclaimed {
						t.Fatalf("restored copy reported as reclaimed: %+v", row)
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
		for _, repeat := range []bool{false, true} {
			t.Run(fmt.Sprintf("memory=%t/repeat=%t", memory, repeat), func(t *testing.T) {
				s, p, reclaim := movedQuotaFixture(t, memory)
				id, slot := moveQuotaFile(t, s, p, "item")
				if repeat {
					undoHistoryHead(t, s, p, id)
					_, err := s.Redo(t.Context(), "repeat", p, SourceHistoryMutationRequest{ExpectedEntryID: id})
					testutil.FailErr(t, "repeat deletion", err)
					slot = filepath.Join(filepath.Dir(slot), recoverySlotName("repeat"))
				}
				const undo = "restore-item"
				_, err := s.Undo(t.Context(), undo, p, SourceHistoryMutationRequest{ExpectedEntryID: id})
				testutil.FailErr(t, "restore item", err)
				_, err = s.Create(t.Context(), "drop-redo", p, SourceEntryCreateRequest{
					RootID: p.Roots[0].ID, Path: "another", Kind: SourceEntryFile,
				})
				testutil.FailErr(t, "replace undone history with a new action", err)
				redo, err := s.History.historyEntry(t.Context(), p.ID, "undone", "ASC")
				testutil.FailErr(t, "read redo history", err)
				if redo != nil {
					t.Fatal("old redo still available")
				}
				_, err = s.Undo(t.Context(), "late", p, SourceHistoryMutationRequest{ExpectedEntryID: id})
				if !errors.Is(err, ErrSourceHistoryChanged) || errors.Is(err, ErrSourceTrashUnavailable) {
					t.Fatalf("late undo after successful restore: %v", err)
				}
				expired := seedRecoverySlot(t, s, p, "expired", SourceMutationCommitted, true)
				if !memory {
					runJournalRetention(t, s)
					for _, key := range []string{id, "repeat", undo} {
						if _, found, err := s.Journal.load(t.Context(), key); err != nil || found {
							t.Errorf("consumed journal record %q remains: %v", key, err)
						}
					}
				}
				file := filepath.Join(p.Roots[0].Path, "item")
				testutil.FailErr(t, "reuse consumed slot", os.Link(file, slot))
				testutil.FailErr(t, "leave only the new link", os.Remove(file))
				testutil.FailErr(t, "reclaim after history loss", reclaim())
				assertSourceHistoryFile(t, filepath.Dir(slot), filepath.Base(slot), "item")
				if _, err := os.Stat(expired); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("unconsumed expired copy was not retired: %v", err)
				}
			})
		}
	}
}

func runJournalRetention(t *testing.T, s *SourceMutationService) {
	t.Helper()
	old := time.Now().UTC().Add(-2 * db.DefaultOperationJournalRetention)
	_, err := s.Journal.db.ExecContext(t.Context(), "UPDATE source_mutations SET created_at=?", old.Format(time.RFC3339Nano))
	testutil.FailErr(t, "age journal records", err)
	cfg := db.DefaultRetention()
	cfg.Enabled = true
	_, err = db.RunMaintenancePass(t.Context(), s.History.db, cfg, true)
	testutil.FailErr(t, "run journal retention", err)
}

func TestUnsettledRestoreKeepsMove(t *testing.T) {
	for _, memory := range []bool{false, true} {
		for _, status := range []SourceMutationStatus{SourceMutationPrepared, SourceMutationFileApplied, SourceMutationDiverged, SourceMutationFailed} {
			t.Run(fmt.Sprintf("memory=%t/%s", memory, status), func(t *testing.T) {
				s, p, reclaim := movedQuotaFixture(t, memory)
				id, slot := moveQuotaFile(t, s, p, "item")
				const undo = "unfinished"
				stop := errors.New("stop after restore")
				s.Effects.relocate = func(from, to fseffect.Location, expected string) error {
					testutil.FailErr(t, "perform restore", fseffect.RelocateGuarded(from, to, expected))
					panic(stop)
				}
				func() {
					defer func() {
						if got := recover(); got != stop {
							t.Fatalf("restore interruption: %v", got)
						}
					}()
					_, _ = s.Undo(t.Context(), undo, p, SourceHistoryMutationRequest{ExpectedEntryID: id})
				}()
				s.Effects.relocate = fseffect.RelocateGuarded
				row := recoveryMoveRecord(t, s, undo)
				if !row.Plan.EffectStarted || row.Status != SourceMutationPrepared {
					t.Fatal("restore interrupted outside the effect boundary")
				}
				row.Status = status
				if status == SourceMutationDiverged {
					row.Plan.Disposal = ""
				}
				testutil.FailErr(t, "record interruption", s.Journal.update(t.Context(), row))
				file := filepath.Join(p.Roots[0].Path, "item")
				testutil.FailErr(t, "create a new link to the restored entry", os.Link(file, slot))
				s.History.SetRecoveryQuotaBytes(1)
				testutil.FailErr(t, "apply quota with an unfinished restore", reclaim())
				assertSourceHistoryFile(t, filepath.Dir(slot), filepath.Base(slot), "item")
				if trash := recoveryMoveRecord(t, s, id).Plan.NativeTrash; trash.Reclaiming || trash.Reclaimed {
					t.Fatal("quota selected a copy involved in an unfinished restore")
				}
				if !memory {
					runJournalRetention(t, s)
					recoveryMoveRecord(t, s, undo)
				}
				if status.IsInFlight() {
					testutil.FailErr(t, "settle interrupted restore", s.Recover(t.Context()))
					if got := recoveryMoveRecord(t, s, undo).Status; got != SourceMutationCommitted {
						t.Fatalf("recovered restore status=%s", got)
					}
				} else if memory {
					delete(s.History.history, id)
				} else {
					_, err := s.History.db.ExecContext(t.Context(), "DELETE FROM source_history_entries WHERE id=?", id)
					testutil.FailErr(t, "expire history entry", err)
				}
				testutil.FailErr(t, "leave only the new link", os.Remove(file))
				testutil.FailErr(t, "reclaim after retention", reclaim())
				assertSourceHistoryFile(t, filepath.Dir(slot), filepath.Base(slot), "item")
			})
		}
	}
}

func TestRestoreRejectsUnmatchedMove(t *testing.T) {
	for _, memory := range []bool{false, true} {
		for _, missing := range []bool{false, true} {
			t.Run(fmt.Sprintf("memory=%t/missing=%t", memory, missing), func(t *testing.T) {
				s, p, _ := movedQuotaFixture(t, memory)
				id, _ := moveQuotaFile(t, s, p, "item")
				move := recoveryMoveRecord(t, s, id)
				s.Effects.relocate = func(from, to fseffect.Location, expected string) error {
					testutil.FailErr(t, "restore file", fseffect.RelocateGuarded(from, to, expected))
					if !missing {
						move.Plan.NativeTrash.RecoveryKey = "wrong"
						return s.Journal.update(t.Context(), move)
					}
					if memory {
						delete(s.Journal.memory, id)
						return nil
					}
					_, err := s.Journal.db.ExecContext(t.Context(), "DELETE FROM source_mutations WHERE id=?", id)
					return err
				}
				_, err := s.Undo(t.Context(), "restore", p, SourceHistoryMutationRequest{ExpectedEntryID: id})
				if !errors.Is(err, ErrSourceHistoryChanged) {
					t.Fatalf("restore accepted an unmatched move: %v", err)
				}
				if row := recoveryMoveRecord(t, s, "restore"); row.Status != SourceMutationFileApplied {
					t.Fatalf("lost interrupted restore: %s", row.Status)
				}
				state, err := s.History.State(t.Context(), p.ID)
				testutil.FailErr(t, "read history after refusal", err)
				if state.Undo == nil || state.Undo.ID != id || state.Redo != nil {
					t.Fatalf("partially committed undo: %+v", state)
				}
				assertSourceHistoryFile(t, p.Roots[0].Path, "item", "item")
			})
		}
	}
}
