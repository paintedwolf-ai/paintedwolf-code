package invocation

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
)

type activityCounts struct {
	total, running, waiting, failed, interrupted, refused, uncertain, effects int
	closed, utilityFailures, recovered                                        int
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
