package projectsource

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testutil"
)

type refusedRestoreRecording struct {
	SourceMutationRecorder
	err error
}

func (r refusedRestoreRecording) RecordBatch(context.Context, []sourceledger.RecordInput) error {
	return r.err
}

func (r refusedRestoreRecording) Prepare(context.Context, []sourceledger.RecordInput) (sourceledger.PreparedRecording, error) {
	return nil, r.err
}

func interruptAppliedRestore(t *testing.T, s *SourceMutationService, p *Project, id string) {
	t.Helper()
	refused := errors.New("recording unavailable")
	recorder := s.settlement.recorder
	s.settlement.recorder = refusedRestoreRecording{recorder, refused}
	_, err := s.Undo(t.Context(), "restore", p, SourceHistoryMutationRequest{ExpectedEntryID: id})
	s.settlement.recorder = recorder
	if !errors.Is(err, refused) || recoveryMoveRecord(t, s, "restore").Status != SourceMutationFileApplied {
		t.Fatalf("restore failed outside settlement: %v", err)
	}
}

func restartRestoreService(t *testing.T, s *SourceMutationService) *SourceMutationService {
	t.Helper()
	if s.Journal.db == nil {
		return s
	}
	next := NewSourceMutationService(s.Journal.db, s.settlement.recorder.(*sourceledger.Store))
	testutil.FailErr(t, "run reclamation explicitly", next.Close())
	return next
}

func TestRestoreDivergenceSettlesPublishedMove(t *testing.T) {
	for _, memory := range []bool{false, true} {
		for _, replacement := range []bool{false, true} {
			t.Run(fmt.Sprintf("memory=%t/replaced=%t", memory, replacement), func(t *testing.T) {
				s, p, reclaim := movedQuotaFixture(t, memory)
				id, slot := moveQuotaFile(t, s, p, "item")
				interruptAppliedRestore(t, s, p, id)
				file := filepath.Join(p.Roots[0].Path, "item")
				testutil.FailErr(t, "reuse old slot", os.Link(file, slot))
				testutil.FailErr(t, "remove published name", os.Remove(file))
				if replacement {
					testutil.FailErr(t, "install replacement", os.WriteFile(file, []byte("later"), 0o600))
				}
				s = restartRestoreService(t, s)
				testutil.FailErr(t, "settle changed restore at startup", s.Recover(t.Context()))
				if row := recoveryMoveRecord(t, s, "restore"); row.Status != SourceMutationDiverged {
					t.Errorf("restore status = %s", row.Status)
				}
				move := recoveryMoveRecord(t, s, id).Plan.NativeTrash
				if !move.PutBack || move.PuttingBack != "" || move.Reclaimed {
					t.Errorf("move still claimed: %+v", move)
				}
				s = restartRestoreService(t, s)
				testutil.FailErr(t, "recover a second time", s.Recover(t.Context()))
				state, err := s.History.State(t.Context(), p.ID)
				testutil.FailErr(t, "read history after divergence", err)
				if state.Undo != nil || state.Redo != nil {
					t.Errorf("stale action offered: %+v", state)
				}
				expired := seedRecoverySlot(t, s, p, "expired", SourceMutationCommitted, true)
				if !memory {
					runJournalRetention(t, s)
					if _, found, err := s.Journal.load(t.Context(), id); err != nil || found {
						t.Errorf("settled move retained: found=%v err=%v", found, err)
					}
				}
				s.History.SetRecoveryQuotaBytes(1)
				if !memory {
					reclaim = func() error { return reclaimMovedAsideRecovery(t.Context(), s) }
				}
				testutil.FailErr(t, "reclaim independent copy", reclaim())
				if _, err := os.Lstat(expired); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("blocked unrelated cleanup: %v", err)
				}
				assertSourceHistoryFile(t, filepath.Dir(slot), filepath.Base(slot), "item")
				if replacement {
					assertSourceHistoryFile(t, p.Roots[0].Path, "item", "later")
				} else if _, err := os.Lstat(file); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("replayed relocation: %v", err)
				}
			})
		}
	}
}

func TestRestoreDivergenceRollsBackWithHistory(t *testing.T) {
	s, p, _ := movedQuotaFixture(t, false)
	id, _ := moveQuotaFile(t, s, p, "item")
	interruptAppliedRestore(t, s, p, id)
	testutil.FailErr(t, "remove restored entry", os.Remove(filepath.Join(p.Roots[0].Path, "item")))
	_, err := s.Journal.db.ExecContext(t.Context(), `CREATE TRIGGER refuse_history BEFORE UPDATE ON source_history_entries
 BEGIN SELECT RAISE(ABORT,'history unavailable'); END`)
	testutil.FailErr(t, "prevent history settlement", err)
	if err := s.Recover(t.Context()); err == nil {
		t.Fatal("history failure lost")
	}
	if status := recoveryMoveRecord(t, s, "restore").Status; status != SourceMutationFileApplied {
		t.Fatalf("restore status advanced without history: %s", status)
	}
	if move := recoveryMoveRecord(t, s, id).Plan.NativeTrash; move.PutBack || move.PuttingBack != "restore" {
		t.Fatalf("move advanced without history: %+v", move)
	}
	_, err = s.Journal.db.ExecContext(t.Context(), "DROP TRIGGER refuse_history")
	testutil.FailErr(t, "permit history settlement", err)
	testutil.FailErr(t, "settle divergence after rollback", s.Recover(t.Context()))
	if status := recoveryMoveRecord(t, s, "restore").Status; status != SourceMutationDiverged {
		t.Fatalf("status after rollback recovery: %s", status)
	}
}

func TestUnavailableUndoDoesNotReleaseUnconfirmedMove(t *testing.T) {
	for _, memory := range []bool{false, true} {
		t.Run(fmt.Sprint(memory), func(t *testing.T) {
			s, p, reclaim := movedQuotaFixture(t, memory)
			id, slot := moveQuotaFile(t, s, p, "item")
			testutil.FailErr(t, "move recovery entry aside", os.Rename(slot, slot+".saved"))
			_, err := s.Undo(t.Context(), "restore", p, SourceHistoryMutationRequest{ExpectedEntryID: id})
			if !errors.Is(err, ErrSourceTrashUnavailable) {
				t.Fatalf("missing recovery entry = %v", err)
			}
			state, err := s.History.State(t.Context(), p.ID)
			testutil.FailErr(t, "read unavailable action", err)
			if state.Undo != nil || state.Redo != nil {
				t.Fatalf("unavailable action still offered: %+v", state)
			}
			testutil.FailErr(t, "return unconfirmed copy", os.Rename(slot+".saved", slot))
			s.History.SetRecoveryQuotaBytes(1)
			testutil.FailErr(t, "apply quota without a settlement", reclaim())
			assertSourceHistoryFile(t, filepath.Dir(slot), filepath.Base(slot), "item")
			if move := recoveryMoveRecord(t, s, id).Plan.NativeTrash; move.PutBack || move.Reclaimed || move.PuttingBack != "restore" {
				t.Fatalf("availability settled the move: %+v", move)
			}
		})
	}
}

func TestDirectUndoReportsPublishedDivergence(t *testing.T) {
	for _, memory := range []bool{false, true} {
		t.Run(fmt.Sprint(memory), func(t *testing.T) {
			s, p, _ := movedQuotaFixture(t, memory)
			id, _ := moveQuotaFile(t, s, p, "item")
			interruptAppliedRestore(t, s, p, id)
			testutil.FailErr(t, "remove published entry", os.Remove(filepath.Join(p.Roots[0].Path, "item")))
			_, err := s.Undo(t.Context(), "restore", p, SourceHistoryMutationRequest{ExpectedEntryID: id})
			if !errors.Is(err, ErrSourceMutationDiverged) {
				t.Fatalf("direct Undo after publication = %v", err)
			}
			if status := recoveryMoveRecord(t, s, "restore").Status; status != SourceMutationDiverged {
				t.Fatalf("direct Undo status = %s", status)
			}
		})
	}
}
