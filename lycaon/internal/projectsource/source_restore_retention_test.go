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

func refuseRestore(t *testing.T, s *SourceMutationService, p *Project) string {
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
	return id
}

func retryFailedRestore(t *testing.T, s *SourceMutationService, p *Project) string {
	t.Helper()
	id := refuseRestore(t, s, p)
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

func TestFailedRestoreReturnsMoveToQuota(t *testing.T) {
	for _, memory := range []bool{false, true} {
		t.Run(fmt.Sprint(memory), func(t *testing.T) {
			s, p, reclaim := movedQuotaFixture(t, memory)
			id, slot := moveQuotaFile(t, s, p, "item")
			refusal := errors.New("refused before rename")
			s.Effects.relocate = func(from, to fseffect.Location, expected string) error { return refusal }
			_, err := s.Undo(t.Context(), "refused", p, SourceHistoryMutationRequest{ExpectedEntryID: id})
			if !errors.Is(err, refusal) {
				t.Fatalf("restore error = %v", err)
			}
			assertSourceHistoryFile(t, filepath.Dir(slot), filepath.Base(slot), "item")
			s.History.SetRecoveryQuotaBytes(1)
			testutil.FailErr(t, "reconsider the retained copy", reclaim())
			if _, err := os.Lstat(slot); !errors.Is(err, os.ErrNotExist) || !recoveryMoveRecord(t, s, id).Plan.NativeTrash.Reclaimed {
				t.Fatalf("failed restore kept the intact copy out of quota: %v", err)
			}
		})
	}
}

func interruptRestore(t *testing.T, s *SourceMutationService, p *Project, op string, req SourceHistoryMutationRequest) {
	t.Helper()
	stop := errors.New("stop before relocation")
	s.Effects.relocate = func(from, to fseffect.Location, expected string) error { panic(stop) }
	func() {
		defer func() {
			if got := recover(); got != stop {
				t.Fatalf("interruption = %v", got)
			}
		}()
		_, _ = s.Undo(t.Context(), op, p, req)
	}()
	s.Effects.relocate = fseffect.RelocateGuarded
}

func TestInterruptedRestoreBeforeRelocation(t *testing.T) {
	for _, memory := range []bool{false, true} {
		t.Run(fmt.Sprint(memory), func(t *testing.T) {
			s, p, reclaim := movedQuotaFixture(t, memory)
			id, slot := moveQuotaFile(t, s, p, "item")
			req := SourceHistoryMutationRequest{ExpectedEntryID: id}
			interruptRestore(t, s, p, "started", req)
			if !recoveryMoveRecord(t, s, "started").Plan.EffectStarted {
				t.Fatal("missing restore start")
			}
			s.History.SetRecoveryQuotaBytes(1)
			testutil.FailErr(t, "preserve active move", reclaim())
			if !memory {
				runJournalRetention(t, s)
			}
			if _, err := s.Undo(t.Context(), "competing", p, req); !errors.Is(err, ErrSourceHistoryChanged) {
				t.Fatalf("concurrent restore = %v", err)
			}
			assertSourceHistoryFile(t, filepath.Dir(slot), filepath.Base(slot), "item")
			testutil.FailErr(t, "settle interrupted attempt", s.Recover(t.Context()))
			if row := recoveryMoveRecord(t, s, "started"); row.Status != SourceMutationFailed {
				t.Fatalf("interrupted attempt = %s", row.Status)
			}
			if memory {
				delete(s.Journal.memory, "started")
			} else {
				runJournalRetention(t, s)
			}
			if _, found, err := s.Journal.load(t.Context(), "started"); err != nil || found {
				t.Fatalf("ended restore not expired: found=%v err=%v", found, err)
			}
			undoHistoryHead(t, s, p, id)
			testutil.FailErr(t, "clean up after retry", reclaim())
			assertSourceHistoryFile(t, p.Roots[0].Path, "item", "item")
		})
	}
}

func TestRestoreReplayVerifiesBeforeRetry(t *testing.T) {
	for _, memory := range []bool{false, true} {
		t.Run(fmt.Sprint(memory), func(t *testing.T) {
			s, p, _ := movedQuotaFixture(t, memory)
			id, slot := moveQuotaFile(t, s, p, "item")
			req := SourceHistoryMutationRequest{ExpectedEntryID: id}
			interruptRestore(t, s, p, "replay", req)
			if _, err := s.Undo(t.Context(), "replay", p, req); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("in-flight replay = %v", err)
			}
			assertSourceHistoryFile(t, filepath.Dir(slot), filepath.Base(slot), "item")
			if status := recoveryMoveRecord(t, s, "replay").Status; status != SourceMutationFailed {
				t.Fatalf("unapplied replay = %s", status)
			}
			_, err := s.Undo(t.Context(), "replay", p, req)
			testutil.FailErr(t, "retry after failed replay", err)
			assertSourceHistoryFile(t, p.Roots[0].Path, "item", "item")
		})
	}
}

func TestRestoreKeepsReusedSlotAfterHistoryExpiry(t *testing.T) {
	for _, memory := range []bool{false, true} {
		for _, status := range []SourceMutationStatus{SourceMutationDiverged, SourceMutationFailed} {
			t.Run(fmt.Sprintf("memory=%t/%s", memory, status), func(t *testing.T) {
				s, p, reclaim := movedQuotaFixture(t, memory)
				id, slot := moveQuotaFile(t, s, p, "item")
				file := filepath.Join(p.Roots[0].Path, "item")
				s.Effects.relocate = func(from, to fseffect.Location, expected string) error {
					testutil.FailErr(t, "move the original", fseffect.RelocateGuarded(from, to, expected))
					testutil.FailErr(t, "reuse the name", os.Link(file, slot))
					testutil.FailErr(t, "leave only the new link", os.Remove(file))
					if status == SourceMutationDiverged {
						return fseffect.ErrPostcondition
					}
					return &fseffect.PublicationError{Result: fseffect.Result{Publication: fseffect.PublicationReplaced}, Cause: errors.New("directory sync failed")}
				}
				if _, err := s.Undo(t.Context(), "lost", p, SourceHistoryMutationRequest{ExpectedEntryID: id}); err == nil {
					t.Fatal("unexpected restore success")
				}
				if row := recoveryMoveRecord(t, s, "lost"); row.Status != status {
					t.Fatalf("restore status = %s", row.Status)
				}
				s.History.SetRecoveryQuotaBytes(1)
				testutil.FailErr(t, "check quota before expiry", reclaim())
				if memory {
					delete(s.History.history, id)
					delete(s.Journal.memory, "lost")
				} else {
					_, err := s.History.db.ExecContext(t.Context(), "DELETE FROM source_history_entries WHERE id=?", id)
					testutil.FailErr(t, "expire history", err)
					runJournalRetention(t, s)
				}
				_, found, err := s.Journal.load(t.Context(), "lost")
				testutil.FailErr(t, "check failed operation expiry", err)
				if found {
					t.Error("retention kept a terminal restore")
				}
				testutil.FailErr(t, "reclaim after independent expiry", reclaim())
				testutil.FailErr(t, "recover after expiry", s.Recover(t.Context()))
				assertSourceHistoryFile(t, filepath.Dir(slot), filepath.Base(slot), "item")
				if trash := recoveryMoveRecord(t, s, id).Plan.NativeTrash; trash.Reclaimed || trash.PutBack {
					t.Fatal("uncertain move was settled")
				}
			})
		}
	}
}

func TestRestoreStartRollsBackWithMove(t *testing.T) {
	s, p, _ := movedQuotaFixture(t, false)
	id, slot := moveQuotaFile(t, s, p, "item")
	_, err := s.Journal.db.ExecContext(t.Context(), `CREATE TRIGGER reject_start BEFORE UPDATE ON source_mutations
 WHEN OLD.kind='delete' BEGIN SELECT RAISE(ABORT,'move unavailable'); END`)
	testutil.FailErr(t, "refuse move update", err)
	if _, err := s.Undo(t.Context(), "refused", p, SourceHistoryMutationRequest{ExpectedEntryID: id}); err == nil {
		t.Fatal("restore ignored the move write failure")
	}
	if recoveryMoveRecord(t, s, "refused").Plan.EffectStarted {
		t.Error("restore began despite failure to record it on the move")
	}
	assertSourceHistoryFile(t, filepath.Dir(slot), filepath.Base(slot), "item")
	_, err = s.Journal.db.ExecContext(t.Context(), "DROP TRIGGER reject_start")
	testutil.FailErr(t, "permit move update", err)
	undoHistoryHead(t, s, p, id)
}

func TestRestoreRetryUsesCurrentHead(t *testing.T) {
	for _, memory := range []bool{false, true} {
		for _, advanced := range []bool{false, true} {
			for _, operation := range []string{"failed", "new"} {
				t.Run(fmt.Sprintf("memory=%t/advanced=%t/%s", memory, advanced, operation), func(t *testing.T) {
					s, p, _ := movedQuotaFixture(t, memory)
					id := refuseRestore(t, s, p)
					move := recoveryMoveRecord(t, s, id)
					slot := move.Plan.NativeTrash.Receipt.Path
					root := p.Roots[0].Path
					var next, nextSlot string
					if advanced {
						next, nextSlot = moveQuotaFile(t, s, p, "later")
					}
					_, err := s.Undo(t.Context(), operation, p, SourceHistoryMutationRequest{ExpectedEntryID: id})
					state, stateErr := s.History.State(t.Context(), p.ID)
					testutil.FailErr(t, "read history after retry", stateErr)
					if advanced {
						if !errors.Is(err, ErrSourceHistoryChanged) || state.Undo == nil || state.Undo.ID != next || state.Redo != nil {
							t.Fatalf("stale Undo: err=%v state=%+v", err, state)
						}
						for name, path := range map[string]string{"item": slot, "later": nextSlot} {
							assertSourceHistoryFile(t, filepath.Dir(path), filepath.Base(path), name)
							if _, err := os.Lstat(filepath.Join(root, name)); !errors.Is(err, os.ErrNotExist) {
								t.Fatalf("restored %s out of order: %v", name, err)
							}
						}
						return
					}
					testutil.FailErr(t, "retry current Undo", err)
					if state.Undo != nil || state.Redo == nil || state.Redo.ID != id {
						t.Fatalf("retry changed wrong entry: %+v", state)
					}
					assertSourceHistoryFile(t, root, "item", "item")
					if _, err := os.Lstat(slot); !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("restored copy still at slot: %v", err)
					}
				})
			}
		}
	}
}
