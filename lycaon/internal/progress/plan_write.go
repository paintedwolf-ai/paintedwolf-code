package progress

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/timelayout"
)

// ErrNoWorkflowRun reports a plan change in a session that runs no workflow. A
// plan belongs to a run.
var ErrNoWorkflowRun = errors.New("resolve progress workflow run: none is active")

// plan is a session's rows with the next numbers to give out.
type plan struct {
	rows                []Row
	nextItem, nextCheck uint64
	// replaced are checks that one commit both declared and replaced.
	replaced []Row
}

func (p *plan) takeItemID() string {
	id := itemID(p.nextItem)
	p.nextItem++
	return id
}

func (p *plan) takeCheckID() uint64 {
	id := p.nextCheck
	p.nextCheck++
	return id
}

func itemID(n uint64) string { return "p" + strconv.FormatUint(n, 10) }

// Hold keeps every other writer of the session's plan waiting until release.
func (s *SQLStore) Hold(ctx context.Context, sessionID string) (release func(), err error) {
	return s.writers.Acquire(ctx, normalizeKey(sessionID))
}

// writePlan makes next the session's plan. Checks are kept until their item is
// removed, so the ones that a later check replaced stay readable.
func writePlan(ctx context.Context, q *db.Queries, key string, before Snapshot, next plan, requestedRunID string) (Snapshot, error) {
	runID := strings.TrimSpace(requestedRunID)
	if runID == "" {
		runID = before.RunID
	}
	if equalRows(next.rows, before.Rows) && next.nextItem == before.NextItemSeq() && next.nextCheck == before.nextCheck() && runID == before.RunID {
		return before, nil
	}
	runID, err := planRun(ctx, q, key, runID)
	if err != nil {
		return Snapshot{}, err
	}
	if err := q.UpsertSessionProgressHeader(ctx, db.UpsertSessionProgressHeaderParams{
		SessionID:     key,
		WorkflowRunID: runID,
		UpdatedAt:     timelayout.Format(nextSnapshotTime(before.version)),
		NextItemSeq:   storedSeq(next.nextItem),
		NextCheckSeq:  storedSeq(next.nextCheck),
	}); err != nil {
		return Snapshot{}, err
	}
	if err := q.DeleteSessionProgressItems(ctx, key); err != nil {
		return Snapshot{}, err
	}
	was := make(map[string]*VerificationRecord, len(before.Rows))
	for _, r := range before.Rows {
		was[r.ID] = r.Verification
	}
	for i, r := range next.rows {
		if err := q.InsertSessionProgressItem(ctx, db.InsertSessionProgressItemParams{
			SessionID: key, ItemID: r.ID, Ord: int64(i), State: r.State, Label: r.Label,
		}); err != nil {
			return Snapshot{}, err
		}
		if err := writeCheck(ctx, q, key, r.ID, was[r.ID], r.Verification, next.nextCheck); err != nil {
			return Snapshot{}, err
		}
	}
	for _, r := range next.replaced {
		if err := writeCheck(ctx, q, key, r.ID, nil, r.Verification, next.nextCheck); err != nil {
			return Snapshot{}, err
		}
	}
	if err := q.DeleteSessionProgressChecksWithoutItem(ctx, key); err != nil {
		return Snapshot{}, err
	}
	return querySnapshot(ctx, q, key)
}

func writeCheck(ctx context.Context, q *db.Queries, key, item string, was, now *VerificationRecord, nextCheck uint64) error {
	if now == nil || reflect.DeepEqual(was, now) {
		return nil
	}
	raw, err := json.Marshal(now)
	if err != nil {
		return err
	}
	if was != nil && was.CheckID == now.CheckID {
		return q.UpdateSessionProgressCheck(ctx, db.UpdateSessionProgressCheckParams{
			RecordJson: string(raw), SessionID: key, CheckID: storedSeq(now.CheckID),
		})
	}
	return q.InsertSessionProgressCheck(ctx, db.InsertSessionProgressCheckParams{
		SessionID: key, CheckID: storedSeq(now.CheckID), ItemID: item, AppliedSeq: storedSeq(nextCheck), RecordJson: string(raw),
	})
}

// planRun returns the run that a change of the plan belongs to.
func planRun(ctx context.Context, q *db.Queries, key, runID string) (string, error) {
	if runID == "" {
		run, err := q.ActiveWorkflowRunBySession(ctx, key)
		if db.IsNoRows(err) {
			return "", ErrNoWorkflowRun
		}
		if err != nil {
			return "", fmt.Errorf("resolve progress workflow run: %w", err)
		}
		runID = run.ID
	}
	run, err := q.GetWorkflowRun(ctx, runID)
	if err != nil {
		return "", fmt.Errorf("read progress workflow run: %w", err)
	}
	if run.SessionID != key {
		return "", errors.New("progress workflow run belongs to another session")
	}
	return runID, nil
}

func storedSeq(n uint64) int64 { return int64(min(max(n, 1), math.MaxInt64)) } //nolint:gosec // G115 — bounded above.
