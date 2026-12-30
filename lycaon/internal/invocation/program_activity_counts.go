package invocation

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"

	"github.com/lycaon/lycaon/pkg/api"
)

type activityCounts struct {
	total, running, waiting, failed, interrupted, refused, uncertain, effects int
	closed, utilityFailures, recovered                                        int
}

func activityRowCounts(a api.CommandActivity) activityCounts {
	c := activityCounts{total: a.ExecutionCount, waiting: a.WaitingCount, effects: a.CompletedEffects, uncertain: a.UncertainEffects}
	for _, step := range a.Steps {
		c.running += step.Running
		c.failed += step.Failed
		c.interrupted += step.Interrupted
		c.refused += step.Refused
	}
	return c
}

func activityStepState(c activityCounts) api.CommandActivityState {
	switch {
	case c.waiting > 0:
		return api.CommandActivityStateWaiting
	case c.running > 0:
		return api.CommandActivityStateRunning
	case c.refused > 0 && c.refused == c.total && c.effects == 0 && c.uncertain == 0:
		return api.CommandActivityStateRefused
	case c.refused > 0:
		return api.CommandActivityStateFailed
	case c.interrupted > 0:
		return api.CommandActivityStateInterrupted
	case c.failed > 0:
		return api.CommandActivityStateFailed
	default:
		return api.CommandActivityStateCompleted
	}
}

func (c *activityCounts) recoverUtilityExits() {
	c.failed -= c.utilityFailures
	c.recovered = c.utilityFailures
}

// Repetitions are classified in SQL without decoding execution bodies.
func readActivityCounts(ctx context.Context, tx *sql.Tx, program string) (groups []activityGroup, err error) {
	rows, err := tx.QueryContext(ctx, activityCountsSQL, program, backgroundOperation)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	for rows.Next() {
		var g activityGroup
		c := &g.counts
		if err := rows.Scan(&g.ordinal, &c.total, &c.running, &c.waiting, &c.failed, &c.interrupted, &c.refused, &c.uncertain, &c.effects, &c.closed, &c.utilityFailures); err != nil {
			return nil, err
		}
		groups = append(groups, g)
	}
	return groups, rows.Err()
}

//go:embed activity_counts.sql
var activityCountsSQL string
