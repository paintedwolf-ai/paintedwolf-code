package projectsource

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/sourcefeed"
	"github.com/lycaon/lycaon/internal/sourceledger"
)

type sourceSettlement struct {
	db       db.Handle
	recorder SourceMutationRecorder
	Journal  *SourceMutationJournal
	History  *SourceHistory
}

// commit atomically records attribution, events, and completion.
func (s *sourceSettlement) commit(ctx context.Context, row *sourceMutationRow) error {
	if s.db == nil {
		return s.commitWithoutStore(ctx, row)
	}
	delivery, err := s.commitOnce(ctx, row)
	if err != nil {
		return s.noteCommitFailure(ctx, row, err)
	}
	delivery.DeliverCommitted()
	notifySourceMutation(ctx, row.Plan)
	return nil
}

// commitOnce closes its transaction before failure tracking.
func (s *sourceSettlement) commitOnce(ctx context.Context, row *sourceMutationRow) (*sourcefeed.StagedDelivery, error) {
	deliveries, err := s.commitRowsOnce(ctx, []*sourceMutationRow{row})
	if err != nil {
		return nil, err
	}
	return deliveries[0], nil
}

func commitSourceMutationTxWithCache(ctx context.Context, tx *sql.Tx, row *sourceMutationRow, response json.RawMessage, completedPlan any, updatedAt time.Time, history *sourceHistoryEntry, quotaBytes int64, prepared sourceledger.PreparedRecording, cache *sourceledger.TxBatchCache, emitEvent, deferJournalUpdate bool) (*sourcefeed.StagedDelivery, error) {
	var delivery *sourcefeed.StagedDelivery
	if row.Plan.Changed {
		var recorded sourceledger.TrackedFile
		if prepared != nil {
			var err error
			if cache != nil {
				if batchRec, ok := prepared.(sourceledger.BatchPreparedRecording); ok {
					recorded, err = batchRec.CommitTxWithCache(ctx, tx, cache)
				} else {
					recorded, err = prepared.CommitTx(ctx, tx)
				}
			} else {
				recorded, err = prepared.CommitTx(ctx, tx)
			}
			if err != nil {
				return nil, err
			}
		}
		if emitEvent {
			changes := row.Plan.sourceChanges()
			if row.Plan.Kind == "rename" && len(changes) == 1 {
				if changes[0].EchoSHA256 == "" && recorded.ContentSHA256 != "" {
					changes[0].EchoSHA256 = recorded.ContentSHA256
				}
				if changes[0].EchoGitOID == "" && recorded.ContentGitOID != "" {
					changes[0].EchoGitOID = recorded.ContentGitOID
				}
			}
			var err error
			delivery, err = sourcefeed.EmitBatchTx(ctx, tx, changes)
			if err != nil {
				return nil, err
			}
		}
	}
	if usesRecoveryMove(&row.Plan) {
		if _, err := changeRecoveryMoveTx(ctx, tx, row, completeRestore); err != nil {
			return nil, err
		}
	}
	if err := commitSourceHistoryTx(ctx, tx, row.Plan, history, quotaBytes, updatedAt); err != nil {
		return nil, err
	}
	if deferJournalUpdate {
		return delivery, nil
	}
	_, err := tx.ExecContext(ctx, `UPDATE source_mutations SET status=?, response_json=?, error=?, updated_at=?, plan_json=COALESCE(?,plan_json) WHERE id=?`,
		SourceMutationCommitted, nullableSourceResponse(response), "", updatedAt.Format(time.RFC3339Nano), completedPlan, row.ID)
	return delivery, err
}

// noteCommitFailure leaves the operation recoverable at file_applied.
func (s *sourceSettlement) noteCommitFailure(ctx context.Context, row *sourceMutationRow, cause error) error {
	row.Error = cause.Error()
	if err := s.Journal.update(ctx, row); err != nil {
		return errors.Join(cause, fmt.Errorf("record source mutation commit failure: %w", err))
	}
	return cause
}

// commitWithoutStore orders writes for the in-memory service.
func (s *sourceSettlement) commitWithoutStore(ctx context.Context, row *sourceMutationRow) error {
	history, err := s.History.buildSourceHistoryEntry(ctx, row.ID, &row.Plan, row.memory)
	if err != nil {
		return err
	}
	if row.Plan.Changed {
		if s.recorder != nil {
			if err := s.recorder.RecordBatch(ctx, row.Plan.ledgerInputs(row.ID)); err != nil {
				return s.noteCommitFailure(ctx, row, err)
			}
		}
		if err := sourcefeed.EmitBatch(ctx, row.Plan.sourceChanges()); err != nil {
			return s.noteCommitFailure(ctx, row, err)
		}
	}
	if err := s.commitMemory(row, history); err != nil {
		return s.noteCommitFailure(ctx, row, err)
	}
	notifySourceMutation(ctx, row.Plan)
	return nil
}

func notifySourceMutation(ctx context.Context, plan sourceMutationPlan) {
	byRoot := map[string][]string{}
	var collect func(sourceMutationPlan)
	collect = func(current sourceMutationPlan) {
		if current.Kind == "batch_write" {
			for _, write := range current.Writes {
				collect(write)
			}
			return
		}
		if !current.Changed || strings.TrimSpace(current.RootPath) == "" {
			return
		}
		byRoot[current.RootPath] = append(byRoot[current.RootPath], sourceMutationPaths(current)...)
	}
	collect(plan)
	for root, paths := range byRoot {
		notifySourceRootPaths(ctx, root, paths)
	}
}

func notifySourceRootPaths(ctx context.Context, root string, paths []string) {
	repochange.Notify(ctx, repochange.Event{
		ProjectDir: root, Kind: repochange.WorktreeChanged,
		Paths: paths, Source: repochange.SourceMutation,
	})
}

func sourceMutationPaths(plan sourceMutationPlan) []string {
	out := make([]string, 0, 3)
	seen := make(map[string]struct{}, 3)
	for _, candidate := range []string{plan.Path, plan.FromPath, plan.ToPath} {
		candidate = strings.TrimSpace(candidate)
		if candidate == "" {
			continue
		}
		if _, ok := seen[candidate]; ok {
			continue
		}
		seen[candidate] = struct{}{}
		out = append(out, candidate)
	}
	if len(out) == 0 {
		return []string{"."}
	}
	return out
}

// Publish history and both journal outcomes under the same locks. No
// recorder or filesystem callback runs inside this critical section.
func (s *sourceSettlement) commitMemory(row *sourceMutationRow, history *sourceHistoryEntry) error {
	s.History.stateMu.Lock()
	defer s.History.stateMu.Unlock()
	s.Journal.stateMu.Lock()
	defer s.Journal.stateMu.Unlock()

	var move *sourceMutationRow
	if usesRecoveryMove(&row.Plan) {
		var err error
		move, _, err = nextRecoveryMove(row, completeRestore, s.Journal.loadMoveLocked)
		if err != nil {
			return err
		}
	}
	if err := s.History.commitSourceHistoryMemoryLocked(row.Plan, history); err != nil {
		return err
	}
	if move != nil {
		s.Journal.memory[move.ID] = move
	}
	row.Status, row.Response, row.Error = SourceMutationCommitted, append(json.RawMessage(nil), row.Plan.Response...), ""
	row.UpdatedAt = time.Now().UTC()
	copy := *row
	s.Journal.memory[row.ID] = &copy
	return nil
}
