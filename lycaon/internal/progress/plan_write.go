package progress

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"reflect"
	"slices"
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
	id := ItemID(p.nextItem)
	p.nextItem++
	return id
}

func (p *plan) takeCheckID() uint64 {
	id := p.nextCheck
	p.nextCheck++
	return id
}

// ItemID is the name of the item with that number.
func ItemID(n uint64) string { return "p" + strconv.FormatUint(n, 10) }

// Hold keeps every other writer of the session's plan waiting until release.
func (s *SQLStore) Hold(ctx context.Context, sessionID string) (release func(), err error) {
	return s.writers.Acquire(ctx, normalizeKey(sessionID))
}

// writePlan makes next the session's plan.
func writePlan(ctx context.Context, tx *sql.Tx, key string, before Snapshot, next plan, requestedRunID string) (Snapshot, error) {
	q := db.New(tx)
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
	}
	var checks []*VerificationRecord
	for _, r := range slices.Concat(next.replaced, next.rows) {
		if r.Verification != nil && !reflect.DeepEqual(was[r.ID], r.Verification) {
			checks = append(checks, r.Verification)
		}
	}
	slices.SortFunc(checks, func(a, b *VerificationRecord) int { return cmp.Compare(a.CheckID, b.CheckID) })
	for _, check := range checks {
		if err := WriteCheckTx(ctx, tx, check, next.nextCheck); err != nil {
			return Snapshot{}, err
		}
	}
	return querySnapshot(ctx, tx, key)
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

func storedSeq(n uint64) int64 { return int64(min(max(n, 1), math.MaxInt64)) }
